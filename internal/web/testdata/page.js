// Goes through the page as a user does, with a connection that breaks, and tells the test what it
// found. See page_integration_test.go.
const found = []
const check = (what, ok, more = '') => found.push({ what, ok: !!ok, more: String(more) })
addEventListener('error', e => check('nothing breaks in the page', /ResizeObserver/.test(e.message), `${e.message} at ${e.filename}:${e.lineno}`))
const $ = (what, on = document) => on.querySelector(what)
const sleep = ms => new Promise(done => setTimeout(done, ms))
const wait = async (what, is, time = 15000) => {
  for (const end = Date.now() + time; Date.now() < end; await sleep(20)) {
    const so = await is()
    if (so) return so
  }
  throw new Error(`never: ${what}; the page says ${document.body.innerText}`)
}
const test = async (path, body) => {
  const answer = await fetch('/test/' + path, body === undefined ? {} : { method: 'POST', body: JSON.stringify(body) })
  return answer.headers.get('Content-Type')?.includes('json') ? answer.json() : null
}
const button = name => [...document.querySelectorAll('button')].find(b => b.textContent === name || b.getAttribute('aria-label') === name)
const click = async name => (await wait(`a button ${name}`, () => button(name))).click()
const type = (text, field = $('#text')) => {
  field.value = text
  field.dispatchEvent(new Event('input'))
}
const open = async id => {
  location.hash = 'chat/' + id
  await wait('the field of ' + id, () => $('#text') && $('#title').textContent === { a: 'First', b: 'Second' }[id])
}
const has = text => [...document.querySelectorAll('#talk > .me')].some(e => e.innerText.trim() === text)
const me = text => ({ kind: 'me', text })
const banner = () => $('#chat .lost').innerText
const online = yes => {
  Object.defineProperty(navigator, 'onLine', { get: () => yes, configurable: true })
  dispatchEvent(new Event(yes ? 'online' : 'offline'))
}

async function door() {
  await wait('word that kode does not answer', () => $('#door .away'))
  await test('answer')
  await click('Try again')
  const field = await wait('the sign-in', () => $('#code'))
  type('ABCD', field)
  await sleep(700) // the page would have tried again by itself by now
  check('the sign-in stays while a code is typed', $('#code') === field && field.value === 'ABCD', $('#door').innerText)
  type(await test('code'), $('#code'))
  await click('Sign in')
  await wait('the sessions', () => $('#rows .row'))
}

async function drafts() {
  await open('a')
  type('for the first')
  await open('b')
  check('a draft is not in another session', $('#text').value === '', $('#text').value)
  type('for the second')
  await open('a')
  check('a draft is there again', $('#text').value === 'for the first', $('#text').value)
  await click('Send')
  check('the field is empty once it is sent', $('#text').value === '', $('#text').value)
  await wait('the message', async () => (await test('sent')).includes('a: for the first'))
  await test('holds', [me('for the first')])
  await wait('one bubble of it', () => has('for the first') && !$('#tail .me'))
}

// late sends first, whose answer gets lost, has typed in the field then, and lets first arrive.
async function late(first, typed, before) {
  await test('lose')
  type(first)
  await click('Send')
  await wait('it is back in the field', () => $('#text').value === first && $('#wrong').textContent)
  await test('answer')
  type(typed)
  await test('holds', [...before, me(first)])
  await wait('it arrives after all', () => has(first))
  return $('#text').value
}

async function arriving() {
  const a = await late('hi', 'history of the town', [me('for the first')])
  check('what begins like a message that arrived late stays whole', a === 'history of the town', a)
  check('and the draft as well', localStorage.getItem('draft:a') === a, localStorage.getItem('draft:a'))
  const b = await late('hello', 'hello\n\nand more', [me('for the first'), me('hi')])
  check('the message that arrived goes out of the field, and what was typed below it stays', b === 'and more', b)
  const c = await late('hey', 'hey', [me('for the first'), me('hi'), me('hello')])
  check('the field is empty when nothing else was typed', c === '', c)
  const before = [me('for the first'), me('hi'), me('hello'), me('hey')]
  await test('lose')
  await test('then', [...before, me('locked')])
  let back = false
  const look = () => { back ||= $('#text').value === 'locked' }
  type('locked')
  await click('Send')
  online(false) // a phone that wakes up has no network at first
  $('#text').addEventListener('input', look)
  await wait('the message whose answer alone was lost', () => has('locked'))
  await sleep(500)
  $('#text').removeEventListener('input', look)
  online(true)
  check('a message that is there never goes back into the field', !back && !$('#text').value && !$('#wrong').textContent, $('#wrong').textContent)
  type('later')
  await click('Send')
  await wait('that it is back in the field', () => $('#text').value === 'later')
  await test('waits?text=later')
  await wait('it among those that wait to be read', () => $('#tail').innerText.includes('later'))
  check('one that waits over there is not in the field as well', !$('#text').value && !$('#wrong').textContent, $('#text').value + $('#wrong').textContent)
  await test('answer')
  await test('waits')
  const sent = (await test('sent')).filter(s => s.startsWith('a: '))
  check('each message was sent once', new Set(sent).size === sent.length, sent)
}

async function answers() {
  await open('a')
  check('nothing about notifications stands over a conversation', !$('#chat').innerText.includes('Hear from kode') && $('#list #welcome'))
  button('Got it').click()
  check('and it goes once it was read', !$('#welcome'))
  // A phone throws a page away that is out of sight, and loads it anew. To the question that is the same.
  const again = async () => {
    const was = $('#chat-ask')
    await open('b')
    location.hash = 'chat/a'
    await wait('the question once more', () => $('#chat-ask') && $('#chat-ask') !== was && !$('#chat-ask.early'))
  }
  await test('asks?text=parts')
  await wait('the questions', () => $('#chat-ask') && !$('#chat-ask.early'))
  const choices = () => [...document.querySelectorAll('#chat-ask input')]
  choices()[1].click()
  type('with a map', $('#chat-ask textarea'))
  choices()[3].click()
  await again()
  check('what was chosen and written stays with a question', !choices()[1].checked && $('#chat-ask textarea').value === 'with a map' && choices()[3].checked && !button('Send').disabled, $('#chat-ask').innerText)
  await click('Send')
  await wait('the answers', async () => (await test('sent')).some(s => s.startsWith('a answers 0')))
  await test('answered')
  await test('asks')
  await wait('the question', () => $('#chat-ask') && !$('#chat-ask.early'))
  await click('Decline…')
  await wait('the decline sheet', () => $('#sheet').open && $('#sheet textarea'))
  button('Cancel').click() // the second tap of two within 700ms settle
  check('a double tap on Decline keeps the decline sheet open', $('#sheet').open)
  type('leave the footer alone', $('#sheet textarea'))
  await sleep(800)
  await click('Cancel')
  check('cancel closes the decline sheet', !$('#sheet').open)
  const draftBtnNow = button('Decline… (draft)')
  check('closing the decline sheet with text updates the button to show draft', !!draftBtnNow)
  ;(draftBtnNow || button('Decline…')).click()
  await wait('reopened decline sheet', () => $('#sheet').open && $('#sheet textarea'))
  check('reopening Decline on the same question keeps the typed draft', $('#sheet textarea').value === 'leave the footer alone', JSON.stringify($('#sheet textarea').value))
  await sleep(800)
  await click('Cancel')
  await again()
  await click('Decline… (draft)')
  await wait('the decline sheet with draft', () => $('#sheet').open && $('#sheet textarea'))
  check('the words to a decline stay with it', $('#sheet textarea').value === 'leave the footer alone', $('#sheet textarea').value)
  await sleep(800)
  await click('Cancel')
  await test('answered')
  await wait('the field', () => $('#text'))
  check('they are not lost with a question that somebody else has answered', $('#text').value === 'leave the footer alone', $('#text').value)
  type('')
  await test('asks')
  await wait('the question', () => $('#chat-ask') && !$('#chat-ask.early'))
  await click('Decline…')
  await wait('the decline sheet', () => $('#sheet').open && $('#sheet textarea'))
  type('use the other one', $('#sheet textarea'))
  $('#chat .tip')?.remove()
  await sleep(800)
  await test('lose')
  await click('Send decline')
  const lost = await wait('word of it', () => $('#sheet .err').textContent || $('#chat-ask .err').textContent)
  await wait('how long it waits, counted down', () => /refused in 5\d seconds, and kode goes on/.test($('#chat-ask').innerText))
  check('an answer that got lost may have arrived', lost === 'kode did not answer, so this may not have arrived. Answer once more: the first one that arrives counts.', lost)
  await test('answer')
  await test('answered')
  await wait('the field', () => $('#text'))
  await sleep(300)
  check('it was that of this page, with its words', !$('#text').value && !$('#chat .tip') && !$('#sheet').open, $('#text').value + $('#chat .tip')?.innerText)
  type('half a thought')
  await test('asks')
  await wait('the question', () => $('#chat-ask') && !$('#chat-ask.early'))
  await click('Decline…')
  await wait('the decline sheet', () => $('#sheet').open && $('#sheet textarea'))
  type('not today', $('#sheet textarea'))
  const high = document.documentElement.style.getPropertyValue('--high')
  Object.defineProperty(visualViewport, 'height', { get: () => 220, configurable: true }) // a keyboard opens
  visualViewport.dispatchEvent(new Event('resize'))
  await sleep(200)
  const place = $('#sheet textarea').getBoundingClientRect()
  check('the field for a word stays in sight when the keyboard opens', place.top >= 0 && place.bottom <= 220, `${place.top} to ${place.bottom}`)
  delete visualViewport.height
  document.documentElement.style.setProperty('--high', high)
  await sleep(600)
  await click('Send decline')
  const said = await wait('the answer', async () => (await test('sent')).find(s => /^a answers 1 .* not today$/.test(s)))
  check('a no has its words', said.endsWith(' not today'), said)
  await wait('the field', () => $('#text'))
  check('what was typed before the question is there again', $('#text').value === 'half a thought', $('#text').value)
  type('')
  await test('answered')
  await test('asks?text=too much')
  await wait('the question that is too large', () => $('#chat-ask') && !$('#chat-ask.early'))
  check('it says so', $('#chat-ask').innerText.includes('too long to show here'), $('#chat-ask').innerText)
  await click('Decline')
  await wait('that it was refused', async () => (await test('sent')).some(s => s.startsWith('a answers -1 ')))
  await test('answered')
}

// offline is a phone without a network whose old connection still says something, as one does that
// breaks off late.
async function offline() {
  await test('lose')
  online(false)
  await wait('word of the network', () => banner().includes('no network'))
  type('without a network')
  await click('Send')
  await wait('what became of it', () => $('#wrong').textContent)
  check('it says what happens to the message', $('#wrong').textContent === 'Not sent, as there is no network. It stays here: tap Send when there is one.', $('#wrong').textContent)
  await test('holds', [me('news')])
  await wait('something that the old connection says', () => has('news'))
  check('the word of the network stays', banner().includes('no network'), banner())
  $('#back').click()
  await sleep(300)
  check('what was at work is not told as if it still were', $('#rows .row').innerText.includes('Was working') && $('#rows .row .pulse-dot').hidden, $('#rows').innerText)
  const pets = document.createElement('span')
  pets.innerHTML = '<i class="spin"></i><span class="pet moves"><svg></svg></span><span class="pulse-dot"></span>'
  $('#list').append(pets)
  check('nothing turns or types', [...pets.querySelectorAll('.spin, svg, .pulse-dot')].every(e => getComputedStyle(e).animationName === 'none'))
  pets.remove()
  check('in the list as well', $('#list .lost').innerText.includes('no network') && $('#app').classList.contains('is-offline'), $('#list').innerText)
  await open('a')
  check('the message stays in the field, with why', $('#text').value === 'without a network' && $('#wrong').textContent.startsWith('Not sent'), $('#text').value + $('#wrong').textContent)
  await test('answer')
  online(true)
  await wait('the end of that', () => !banner() && !$('#app').classList.contains('is-offline'))
  check('and with the network it is', $('#rows .row').innerText.includes('Working') && !$('#rows .row .pulse-dot').hidden, $('#rows').innerText)
  const now = 'Not sent. It stays here: tap Send.'
  check('with the network the line says what to do now', $('#wrong').textContent === now, $('#wrong').textContent)
  const { talkOf } = await import('/chat.js')
  talkOf('a').failed = null // as in a page that was loaded anew
  await open('b')
  await open('a')
  check('and the same in a page that was loaded anew', $('#wrong').textContent === now, $('#wrong').textContent)
  await test('lose')
  await click('Send')
  await wait('that it broke off', () => $('#text').value)
  check('what may have arrived is not called unsent', $('#wrong').textContent === 'This may not have arrived. It stays here: tap Send, and it counts once.', $('#wrong').textContent)
  await test('answer')
  type('')
}

// backwards is the way back of the browser or the phone with a sheet open.
async function backwards() {
  await open('a')
  $('#back').click()
  await wait('the list', () => $('#app').dataset.view === 'list')
  await click('New session')
  await wait('the sheet', () => $('#sheet').open)
  history.back()
  await wait('its end', () => !$('#sheet').open)
  await sleep(400)
  check('back closes the sheet and leaves the list where it is', $('#app').dataset.view === 'list' && location.hash === '', location.hash)
  history.back()
  await wait('the conversation from before', () => $('#app').dataset.view === 'chat')
  check('and once more goes back', location.hash === '#chat/a', location.hash)
}

// commands chooses from the list that / opens.
async function commands() {
  await open('a')
  const menu = () => $('.dock .commands'), next = () => $('.dock .next')
  for (const [name, rest, says] of [['/weekly', '', 'Send runs it.'], ['/goal', ' ', 'Add <what has to be true>, then tap Send.']]) {
    type(name.slice(0, 3))
    const one = await wait('the list of commands', () => !menu().hidden && [...menu().children].find(e => e.innerText.startsWith(name)))
    one.click()
    await sleep(300)
    check(`${name} that was chosen closes the list`, menu().hidden && $('#text').value === name + rest, menu().innerText)
    check('and it says beside the field what comes next', next().textContent === says && next().getBoundingClientRect().bottom <= $('.field').getBoundingClientRect().top, next().textContent)
  }
  $('#dock').style.width = '240px'
  const bar = [...$('.composer-bar').querySelectorAll('button')].filter(e => e.offsetWidth).map(e => e.offsetTop + e.offsetHeight)
  check('what is beside the button stays on one line', Math.max(...bar) - Math.min(...bar) < 4, bar)
  $('#dock').style.width = ''
  type('something else')
  check('for as long as it is there', next().textContent === '')
  type('')
  await click('New session')
  await wait('the folders', () => $('#sheet [data-folder]'))
  type('/go', $('#want'))
  const goal = await wait('the same list for a new session', () => $('#sheet .commands [role=option]'))
  check('only there', menu().hidden, menu().innerText)
  goal.click()
  check('a command can be chosen for a new session', $('#want').value === '/goal ' && $('#sheet .commands').hidden && $('#sheet .next').textContent === 'Add <what has to be true>, then tap Start.', $('#sheet').innerText)
  type('/goal it is whole', $('#want'))
  $('#sheet [data-mode="auto"]').click()
  await test('lose')
  await click('Start')
  const lost = await wait('word of it', () => $('#sheet .err').textContent)
  check('a session whose answer got lost may have begun', lost === 'kode did not answer, so this may have begun already. Tap Start again: it begins once.', lost)
  $('#sheet').close()
  await click('New session')
  await wait('that there are no folders yet', () => $('#sheet .err').textContent && button('Start').disabled)
  await test('answer')
  await wait('the folders, which come by themselves', () => $('#sheet [data-folder]') && !button('Start').disabled && !$('#sheet .err').textContent)
  check('what was written stays, with its mode', $('#want').value === '/goal it is whole' && $('#sheet [data-mode="auto"]')?.getAttribute('aria-pressed') === 'true', $('#want').value)
  await click('Start')
  await wait('the end of the sheet', () => !$('#sheet').open)
  const begun = (await test('sent')).filter(s => s.includes('it is whole'))
  check('and it begins once', begun.length === 1, begun)
}

// elsewhere is what another device does with the same session.
async function elsewhere() {
  await open('a')
  await test('mode?text=auto')
  await wait('the mode', () => $('#btn-mode')?.dataset.mode === 'auto')
  $('#btn-mode').click()
  await wait('the mode chooser open', () => $('#sheet').open || $('#pop-mode').matches(':popover-open'))
  await test('mode?text=plan')
  await sleep(1600) // the list comes by then, and may not change what the user is about to choose
  check('a choice that is open stays as it is', $('#btn-mode').dataset.mode === 'auto', $('#btn-mode').dataset.mode)
  if ($('#sheet').open) $('#sheet').close()
  else $('#pop-mode').hidePopover()
  await sleep(150)
  check('and shows what is so once it is left', $('#btn-mode').dataset.mode === 'plan', $('#btn-mode').dataset.mode)
}

// aloud is what a screen reader is given: each thing once, when it is whole.
async function aloud() {
  await open('a')
  await test('status?text=works')
  await test('holds', [me('go')])
  await wait('the message', () => has('go') && $('#clock'))
  const said = []
  const ear = new MutationObserver(all => { for (const m of all) if (!m.target.parentElement?.closest('[aria-live=off]')) said.push($('#aloud').textContent) })
  ear.observe($('#aloud'), { childList: true, characterData: true, subtree: true })
  for (const text of ['One', 'One **two**', 'One **two** three']) {
    await test('holds', [me('go'), { kind: 'text', text }])
    await wait(text, () => $('#talk').innerText.includes(text.replaceAll('*', '')))
  }
  await sleep(1100)
  check('an answer that is being written is not read out', said.length === 0, JSON.stringify(said))
  check('and neither is the clock', $('#clock').closest('[aria-live=off]') && $('#talk').getAttribute('aria-live') === 'off')
  await test('status?text=done')
  await wait('the end of the turn', () => !$('#clock'))
  check('the answer is read once it is whole', said.length === 1 && said[0] === 'One two three', JSON.stringify(said))
  await test('status?text=works')
  await wait('the next turn', () => $('#clock'))
  await test('holds', [me('go'), { kind: 'text', text: 'One **two** three' }, me('more')])
  await wait('its message', () => has('more'))
  check('and not once more with the next turn', said.length === 1, JSON.stringify(said))
  await test('status?text=done')
  ear.disconnect()
}

// tabs is another tab of the same device, of which a page hears only through what both keep.
async function tabs() {
  const other = (was, is) => {
    if (is) localStorage.setItem('draft:a', is)
    else localStorage.removeItem('draft:a')
    dispatchEvent(new StorageEvent('storage', { key: 'draft:a', oldValue: was, newValue: is }))
  }
  await open('a')
  type('one draft')
  other('one draft', 'one draft, and more')
  check('a draft goes on in the other tab', $('#text').value === 'one draft, and more', $('#text').value)
  other('one draft, and more', null)
  check('what the other tab has sent is not left here', $('#text').value === '', $('#text').value)
  type('mine')
  other('theirs', null)
  check('something else that was typed here stays', $('#text').value === 'mine', $('#text').value)
  type('')
}

// provider is one that refuses for a while.
async function provider() {
  await open('a')
  const says = () => $('#tail').innerText.trim()
  await test('provider?text=' + encodeURIComponent('asks again at 17:48:05: the quota is used up (HTTP 429)'))
  await wait('that it asks again by itself, and when', () => /^The quota is used up \(HTTP 429\)\. kode asks again by itself in [34]\d seconds$/.test(says()))
  const line = $('#again'), at = line.textContent
  await wait('a second less', () => line.textContent !== at)
  check('it counts without being drawn anew', line.isConnected, says())
  const first = await wait('the same in the list', () => [...document.querySelectorAll('#rows .row')].find(e => e.innerText.includes('The quota is used up')))
  await wait('when', () => /notes · asks again by itself in [34]\d seconds/.test(first.innerText))
  await test('provider?text=' + encodeURIComponent('goes on at 17:48: API 429: the quota is used up'))
  await wait('when it goes on', () => says().startsWith('Goes on at 17:48'))
  check('there is no colon left of the reason', /^Goes on at 17:48\s+Go on now$/.test(says()), says())
  check('the reason is not said twice', !says().includes('429') && button('Go on now'), says())
  const row = await wait('the reason in the list', () => [...document.querySelectorAll('#rows .row')].find(e => e.innerText.includes('API 429')))
  check('the list says why before when', row.innerText.includes('API 429: the quota is used up') && row.innerText.includes('notes · goes on at 17:48'), row.innerText)
  check('and it does not look like work', $('.pulse-dot', row).hidden && row.dataset.state === 'later', row.dataset.state)
  const go = () => $('#go').getAttribute('aria-label')
  check('what goes on by itself can be stopped meanwhile', go() === 'Stop', go())
  type('first this')
  check('and written to', go() === 'Send', go())
  type('')
  await test('lose')
  online(false)
  await wait('word of the network', banner)
  await click('Stop')
  await wait('why it did not stop', () => $('#wrong').textContent === 'This device has no network.')
  await test('answer')
  online(true)
  await wait('the end of that', () => !banner())
  await sleep(100)
  check('a line about the connection ends with it', $('#wrong').textContent === '', $('#wrong').textContent)
  await test('status?text=done')
  await wait('the end of it', () => !says())
  check('what is over cannot', go() === 'Send', go())
}

// board shows the Direction B team board: finished calm state, stuck card with inline reply,
// task detail sheet, working/done rows, and team spend breakdown sheet.
async function board() {
  await test('board')
  location.hash = 'team/a'
  await wait('the finished team board', () => $('#team-body .calm-stage') && $('#team-body').innerText.includes('Done · 2'))
  check('a finished team shows calm stage and done tasks', $('#team-body .calm-title').textContent === 'Team finished' && $('#team-body').innerText.includes('2 of 2 tasks done'), $('#team-body').innerText)
  await test('board?text=blocked')
  await wait('the stuck card', () => $('#team-stuck-heading')?.textContent === 'Three')
  check('the stuck card shows owner ask and reply input', $('#team-body').innerText.includes('ann asks:') && $('#team-body').innerText.includes('which one?') && !!$('#team-body .team-reply-input'), $('#team-body').innerText)
  $('#team-body .team-title-btn').click()
  await wait('all there is to know of it', () => $('#sheet').open)
  const all = $('#sheet').innerText
  const [first, second] = $('#sheet .sheet').querySelectorAll('p')
  check('the question to the user comes first, as plain as the text of the page', first.innerText === 'which one?' && getComputedStyle(first).color === getComputedStyle(document.body).color && second.innerText === 'Blocked, ann', all)
  check('a sheet asks its question once', all.split('which one?').length === 2 && all.includes('task 3 blocked') && all.includes('joined'), all)
  $('#sheet').close()

  // Inline reply sends through lead via POST /api/send with task prefix.
  const replyField = $('#team-body .team-reply-input')
  type('use the first one', replyField)
  $('#team-body .team-reply-send').click()
  await wait('inline team reply sent to lead', async () => (await test('sent')).some(s => s.includes('Task #3 (Three) for ann: use the first one')))
  await wait('sent hint on stuck card', () => $('#team-body .settle-line')?.innerText.includes('Sent through the team lead to ann.'))
  check('inline team reply clears input and confirms delivery', replyField.value === '' || !replyField.isConnected)

  // Team spend pill opens breakdown sheet.
  check('team spend pill displays formatted USD cost', !$('#team-cost').hidden && $('#team-cost').textContent === '$0.84', $('#team-cost').textContent)
  $('#team-cost').click()
  await wait('team spend sheet', () => $('#sheet').open && $('#sheet-title').textContent.includes('$0.84'))
  check('team spend sheet lists agents and spend', $('#sheet').innerText.includes('ann') && $('#sheet').innerText.includes('bo') && $('#sheet').innerText.includes('$0.28'), $('#sheet').innerText)
  $('#sheet').close()
}

// told is what the line over the steps says of those that are done, failed or still run.
async function told() {
  await open('a')
  const step = (what, how, state = '', text = '') => ({ kind: 'step', what, how, state, text })
  await test('holds', [me('go'), step('Read', 'a.go'), step('Edited', 'a.go  +1 -1', 'failed', 'it is not there'), step('Ran', 'make', 'runs')])
  const line = await wait('the steps', () => $('details.steps summary')?.innerText.trim())
  check('a step counts as done once it is, and when it worked', line === 'Read 1 file, 1 edit failed, running make', line)
  await test('lose')
  online(false)
  await wait('that nobody knows whether it still does', () => $('details.steps summary').innerText.trim() === 'Read 1 file, 1 edit failed, was running make')
  await test('answer')
  online(true)
  await wait('that it does', () => $('details.steps summary').innerText.trim() === line)
  await test('holds', [me('go'), step('Ran', 'make test', '', '3 tests  passed')])
  await wait('the command', () => $('details.steps summary')?.innerText.trim() === 'Ran 1 command')
  $('details.steps').open = true
  await wait('what it has printed', () => $('details.steps .printed')?.textContent === '3 tests  passed')
  await test('holds', [me('go'), step('Read', 'a.go'), step('Checking whether it may run', 'curl -s x', 'checked')])
  await wait('the step that is checked', () => $('details.steps summary')?.innerText.trim() === 'Read 1 file, checking whether it may run curl -s x')
  await test('holds', [me('go'), step('Edited', 'a.go  +1 -1', 'declined', 'use b.go'), step('Ran', 'rm x', 'refused', 'auto mode refuses this: why')])
  const offer = text => test('holds', [me('go'), step('Ran', 'rm x', 'refused', 'auto mode refuses this: why'), { kind: 'note', what: 'allow', text: 'You can read it and let it run after all: /recap allow 2' }, ...text ? [{ kind: 'shown', what: '/recap allow 2', text }] : []])
  await offer('')
  await click('Let it run after all')
  await wait('the question for it', async () => (await test('sent')).includes('a: /recap allow 2'))
  await offer('it ran once · done · rm x')
  await wait('that it has run', () => $('#talk').innerText.includes('You have let it run.') && !button('Let it run after all'))
  await test('holds', [me('go'), step('Edited', 'a.go  +1 -1', 'declined', 'use b.go'), step('Ran', 'rm x', 'refused', 'auto mode refuses this: why')])
  const nos = await wait('the two that were refused', () => document.querySelectorAll('.said.no').length === 2 && [...document.querySelectorAll('.said.no')].map(e => e.innerText))
  await test('holds', [me('go'), step('Read', 'a.go'), { kind: 'note', state: 'yes', text: 'You said yes to the edit of a.go, and to the next ones. '.repeat(9) }, step('Ran', 'make'), step('Ran', 'rm x', 'refused', 'auto mode refuses this: why')])
  await wait('a yes between two steps', () => $('.said svg.i-yes'))
  const lines = [...$('#talk').children].filter(e => e.matches('.steps, .said')).map(e => {
    const words = document.createRange(), sign = e.querySelector('svg').getBoundingClientRect()
    words.selectNodeContents(e.querySelector('span'))
    const lineRect = words.getClientRects()[0], all = words.getBoundingClientRect()
    return { left: lineRect.left, top: all.top, bottom: all.bottom, off: Math.abs((sign.top + sign.bottom) / 2 - (lineRect.top + lineRect.bottom) / 2) }
  })
  check('what the user has said stands at the edge of the steps, with its sign at the first line', lines.length === 4 && lines.every(l => Math.abs(l.left - lines[0].left) < 1 && l.off < 2), JSON.stringify(lines))
  const gaps = lines.slice(1).map((l, i) => l.top - lines[i].bottom)
  check('and the gaps are even', Math.max(...gaps) - Math.min(...gaps) < 2, gaps)
  check('a no of the user is told from one of kode', /^You said no to the edit of a.go\s+use b.go$/.test(nos[0]) && nos[1].startsWith('Not allowed: rm x'), nos)
  await test('holds', [me('go'), step('Added tasks', 'One, Two'), step('Wrote to', 'chi: iPhone first'), step('Wrote to', 'an: go on')])
  await wait('what a lead does, in words', () => $('details.steps summary')?.innerText.trim() === 'Added tasks, wrote to chi and an')
  await test('status?text=works')
  await test('rows', [{ id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: Date.now(), waiting: ['/recap allow 2'] }, { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: 1 }])
  await wait('what the button will do, in words', () => $('#tail').innerText.includes('Let the refused command run after all') && $('#tail').innerText.includes('kode asks you about it after this turn'))
  await test('rows', [{ id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: Date.now(), waiting: ['/recap allow 2', 'one more line\n'.repeat(17), 'two more lines\n'.repeat(17), 'and the last'] }, { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: 1 }])
  await wait('the last of those that wait, in sight', () => [...document.querySelectorAll('#tail .me')].at(-1)?.innerText.includes('and the last') && $('#scroll').scrollTop > 0 && $('#scroll').scrollHeight - $('#scroll').scrollTop - $('#scroll').clientHeight < 3)
  await test('rows', [{ id: 'a', title: 'First', state: 'done', place: 'x', now: 'goal reached', when: Date.now() }, { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: 1 }])
  await wait('that it works, as the conversation says', () => $('#tail .busy')?.innerText.startsWith('Working'))
  online(false)
  await wait('that it does not any more, as the list has heard', () => !$('#tail .busy') && button('Send'))
  online(true)
  await wait('that it does, as the computer has nothing newer', () => $('#tail .busy')?.innerText.startsWith('Working'))
  await test('status?text=team')
  await wait('that the team works on', () => $('#tail .busy')?.innerText.includes('The team is at work'))
  await test('status?text=done')
  await test('holds', [me('go'), { kind: 'shown', what: '/recap', text: ['since you wrote "go", 10m ago', '/recap all tells what was before', '', 'needs you', '  the goal is not reached, stopped: it · /goal resume goes on with it', '', 'done', '  a.go edited, +2 -0',
    '', 'where its changes are', '  in ~/notes, not committed: a.go', '', 'refused', '  2. curl x · no', '     rm y · by you', '  /recap allow <number> lets one with a number run, once'].join('\n') }])
  const recap = await wait('the recap', () => $('.recap')), rows = [...recap.children]
  check('a recap has headings, and buttons for what the page can do', rows.map(e => (e.matches('h2') ? '# ' : e.matches('button') ? '> ' : '') + e.innerText).join(' | ') === 'Since you wrote "go", 10m ago | > Show the whole session | # Needs you | The goal is not reached, stopped: it | > Go on with the goal | # Done | a.go edited, +2 -0 | # Where its changes are | In ~/notes, not committed: a.go | > Show what changed | # Refused | curl x · no | > Let it run after all | rm y · by you', rows.map(e => e.innerText).join(' | '))
  check('in the letters of the page, at one edge', getComputedStyle(rows[3]).fontFamily === getComputedStyle(document.body).fontFamily && new Set(rows.map(e => Math.round(e.getBoundingClientRect().left))).size === 1, getComputedStyle(rows[3]).fontFamily)
  const old = { kind: 'shown', what: '/recap', text: 'since you wrote "go", 10m ago\n\nwhere its changes are\n  a.go changed, in the copy only. To apply it, type /worktrees\n\nused\n  1 turn' }
  await test('holds', [me('go'), old, { kind: 'note', what: 'changes', text: 'its changes were applied at 08:35: a.go' }])
  await wait('an old recap that knows of it', () => $('.recap')?.innerText.includes('Its changes were applied at 08:35'))
  check('and sends nobody to apply them again', !$('.recap').innerText.includes('/worktrees') && $('.recap').innerText.includes('1 turn'), $('.recap').innerText)
  await test('holds', [me('go'), { kind: 'shown', what: '/recap', text: ['since you wrote "go", 10m ago', '', 'where its changes are', '  in ~/notes, not committed: a.go'].join('\n') }, { kind: 'note', what: 'changes', text: 'its changes were applied to ~/notes' }])
  await wait('applied changes note after recap', () => $('#talk').innerText.includes('its changes were applied to ~/notes'))
  check('a recap replaces its old copy-changes section once changes are applied',
    $('.recap').innerText.includes('Its changes were applied to ~/notes') && !$('.recap button'),
    $('.recap').innerText)
  await offer('cart.py has changed since: tell kode to do it again · if that is refused too, you can let it run')
  await wait('that it cannot run any more', () => $('#talk').innerText.includes('It cannot run as it was any more.') && !button('Let it run after all'))
  await test('holds', [me('go'), { kind: 'note', what: 'changes', text: 'a.go changed, in the copy only. To apply it, type /worktrees in kode on the computer.' }])
  await wait('the changes in a copy', () => button('Show what changed'))
  await test('holds', [me('go'), { kind: 'note', text: 'goal reached · 4 turns\nits changes are in ~/notes, not committed: a.go · /diff shows all changes' }])
  const ends = () => document.querySelectorAll('#talk .goal-end')
  const [end] = await wait('the end of the goal', () => ends().length && ends())
  const words = e => [...e.querySelectorAll('p, button')].filter(e => e.offsetWidth).map(e => e.innerText.trim())
  check('a goal says how it ended and then the rest, with buttons for commands', words(end).join(' | ') === 'Goal reached | Changed in ~/notes, not committed: a.go | 4 turns | Show what changed', words(end).join(' | '))
  const over = { kind: 'note', text: 'goal stopped · 1 turn · 8m 30s · $0.0255 · /goal resume goes on with it\nits changes are in ~/notes, not committed: a.go · /diff shows all changes' }
  await test('status?text=done')
  await test('holds', [me('go'), { kind: 'note', state: 'no', text: 'goal not reached: no key · 2 turns · /goal resume gives it $4 more' }, over])
  await wait('two ends', () => ends().length === 2)
  const [first, last] = ends(), all = last.getBoundingClientRect()
  check('why it was not reached stands below that', words(first).join(' | ') === 'Goal not reached | No key | 2 turns', words(first).join(' | '))
  check('only the last goal can go on', words(last).join(' | ') === 'Goal stopped, not reached | Changed in ~/notes, not committed: a.go | 1 turn · 8m 30s · $0.0255 | Show what changed | Go on with the goal', words(last).join(' | '))
  const boxes = [...last.children].map(e => e.getBoundingClientRect())
  check('nothing stands beside the text', boxes.every((b, i) => !i || b.top >= boxes[i - 1].bottom) && boxes.at(-1).width > Math.min(380, all.width * .9), JSON.stringify(boxes))
  await click('Go on with the goal')
  await wait('that it goes on', async () => (await test('sent')).includes('a: /goal resume'))
}

// wide is what may be wider than the screen.
async function wide() {
  const text = '| Hàm | Làm gì | Đáng lo |\n|---|---|---|\n| `add` | thêm một món | số lượng âm vẫn nhận |\n| `total` | cộng tiền | làm tròn ở đâu? |\n\n```python\ndef total(items):\n    return sum(price * count for _, price, count in items if price and count)\n```'
  $('#talk').style.width = '350px'
  await test('holds', [me('go'), { kind: 'text', text }])
  const [table, code] = [await wait('the table', () => $('#talk table')?.parentElement), $('#talk pre')]
  check('three short columns fit', table.scrollWidth <= table.clientWidth && !table.matches('.goes-right') && table.querySelector('th').offsetHeight < 50, `${table.scrollWidth} in ${table.clientWidth}`)
  const mask = () => getComputedStyle(code).maskImage
  check('code that goes on to the side fades there', await wait('that', () => code.matches('.goes-right')) && !code.matches('.goes-left') && mask() !== 'none', mask())
  code.scrollLeft = 1e4
  await wait('the other edge at its end', () => code.matches('.goes-left:not(.goes-right)'))
  $('#talk').style.width = ''
}

// long is a conversation that gets long while it is open, or comes anew.
async function long() {
  const some = n => Array.from({ length: n }, (_, i) => [me('question ' + i), { kind: 'text', text: 'Answer ' + i }]).flat()
  const shown = () => document.querySelectorAll('#talk > *').length, most = 130 // the page lets go of the older ones once there are three times those that it begins with
  await open('a')
  await test('holds', some(3))
  await wait('its first messages', () => has('question 2'))
  await test('holds', some(200))
  await wait('its last message', () => has('question 199'))
  check('not all of a long conversation is drawn', shown() < most, shown())
  check('and the view is at its end', $('#scroll').scrollHeight - $('#scroll').scrollTop - $('#scroll').clientHeight < 5)
  await test('holds', [])
  await wait('nothing', () => !has('question 199'))
  await test('holds', some(200))
  await wait('all of it once more', () => has('question 199'))
  check('also when all of it has come anew', shown() < most, shown())
}

// composed is a word of an input method, which enter ends. Safari says of that key only that it is 229.
async function composed() {
  await open('a')
  const text = await wait('the field', () => $('#text'))
  text.value = 'nihon'
  text.dispatchEvent(new Event('input', { bubbles: true }))
  const enter = keyCode => text.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', ctrlKey: true, keyCode, bubbles: true, cancelable: true }))
  enter(229)
  await new Promise(done => setTimeout(done, 300))
  check('the enter that ends a word sends nothing', text.value === 'nihon', text.value)
  enter(13)
  await wait('the message', async () => (await test('sent')).includes('a: nihon'))
}

// asking is a step that waits for the user: nothing runs then.
async function asking() {
  await open('a')
  await test('status?text=works')
  await test('holds', [me('go'), { kind: 'step', what: 'Ran', how: 'rm -r old', state: 'runs' }])
  const line = () => $('details.steps summary')?.innerText.trim()
  await wait('the step', () => line() === 'Running rm -r old')
  await test('asks')
  await wait('the question', () => $('#chat-ask'))
  check('a step that is asked about does not run yet', line() === 'Wants to run rm -r old', line())
  await test('answered')
  await wait('the field', () => $('#text'))
  check('and it does once the answer is there', line() === 'Running rm -r old', line())
  await test('status?text=done')
}

// listed is what stands where in the list.
async function listed() {
  const at = new Date().setHours(0, 1, 0, 0), now = Date.now // a minute after midnight
  const a = { id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: at }, b = { id: 'b', title: 'Second', state: 'done', place: 'x', now: 'goal reached', when: at - 120e3 }
  Date.now = () => at
  await test('rows', [{ ...a, state: 'asks', now: 'blocked: which?', byTeam: true, team: { kind: 'Swarm', goal: 'Mend it', done: 1, all: 2, blocked: 1 } }, b])
  const titles = () => [...$('#rows').children].map(e => e.querySelector('.session-row-title')?.textContent || e.textContent)
  await wait('the team', () => titles().includes('Mend it'))
  check('a team that waits for the user stands once, above done sessions', titles().join() === 'Mend it,Second' && $('#rows .teamrow').dataset.state === 'stuck', titles().join())
  await test('rows', [{ ...a, state: 'done', now: 'goal stopped, not reached · /goal resume goes on with it' }, b])
  await wait('the goal that was stopped', () => titles().includes('First'))
  const firstRow = $('#rows .row')
  check('a goal that was stopped stands apart from done', titles().join() === 'First,Second' && firstRow.dataset.state === 'broken' && firstRow.innerText.includes('Goal stopped, not reached'), firstRow.dataset.state + ' ' + firstRow.innerText)
  Date.now = now
  await test('rows', [{ ...a, when: now() }, { ...b, when: now() }])
  await wait('the list as it was', () => titles().includes('First'))
}

// names are two sessions that are called the same.
async function names() {
  const { named } = await import('/ui.js')
  const e = document.createElement('b')
  e.className = 'named'
  e.style.width = '160px'
  document.body.append(e)
  named(e, 'keep the cart free of negative counts · 23:45')
  const [name, own] = e.children
  check('what tells two names apart is not cut', e.textContent.endsWith(' · 23:45') && own.getBoundingClientRect().right <= e.getBoundingClientRect().right && name.scrollWidth > name.clientWidth, e.innerText)
  e.remove()
}

// selecting is a finger on a text while an answer comes.
async function selecting() {
  await open('a')
  const long = n => ({ kind: 'text', text: 'word '.repeat(n) })
  await test('holds', [me('go'), { kind: 'text', text: 'First part.' }, me('more'), long(900)])
  await wait('the answer', () => $('#talk').innerText.length > 4000)
  await sleep(100)
  const at = $('#scroll').scrollTop, text = [...document.querySelectorAll('#talk .it p')][0].firstChild
  getSelection().setBaseAndExtent(text, 0, text, 5)
  await test('holds', [me('go'), { kind: 'text', text: 'First part.' }, me('more'), long(1800)])
  await wait('more of it', () => $('#talk').innerText.length > 8500)
  check('the view stays with a text that is selected', $('#scroll').scrollTop === at && getSelection().toString() === 'First', `${at} to ${$('#scroll').scrollTop}`)
  getSelection().removeAllRanges()
  $('#scroll').scrollTop = 1e9
}

// copied is what the page puts on the clipboard for an answer.
async function copied() {
  const { block, markdown, code } = await import('/blocks.js')
  const text = ['Look:', '```go\nfunc a() {\n\treturn\n}\n```', '| Flag | Does |\n| --- | --- |\n| `a\\|b` | one \\| two |', '````\n```\ninside\n```\n````'].join('\n\n')
  const blocks = await test('blocks?text=' + encodeURIComponent(text))
  check('an answer is copied as it was written', markdown(blocks) === text, markdown(blocks))
  check('and its code with the tabs', code(blocks[1]) === 'func a() {\n\treturn\n}', JSON.stringify(code(blocks[1])))
  const quotedMd = '> Summary:\n> | Key | Value |\n> | --- | --- |\n> | a | `1` |\n>\n> ```go\n> x := 1\n> ```'
  const qBlocks = await test('blocks?text=' + encodeURIComponent(quotedMd))
  const qHost = document.createElement('div')
  qHost.className = 'it'
  qHost.style.width = '350px'
  document.body.append(qHost)
  try {
    qHost.append(...qBlocks.map(block))
    const bq = qHost.querySelector('blockquote')
    const tbl = bq?.querySelector('.it table')
    const codeEl = bq?.querySelector('.it .code-band pre code')
    const codeBg = codeEl ? getComputedStyle(codeEl).backgroundColor : ''
    check('a block quote with a table and code renders nested blocks and copies cleanly',
      !!tbl && tbl.querySelectorAll('th').length === 2 && tbl.querySelectorAll('td').length === 2 &&
      !!codeEl && (codeBg === 'rgba(0, 0, 0, 0)' || codeBg === 'transparent') &&
      bq.scrollWidth <= bq.clientWidth && markdown(qBlocks).includes('> | Key | Value |'),
      JSON.stringify({ hasTbl: !!tbl, codeBg, sw: bq?.scrollWidth, cw: bq?.clientWidth, md: markdown(qBlocks) }))
  } finally {
    qHost.remove()
  }
  const all = []
  for (let i = 0; i < 60; i++) all.push(me('question ' + i), { kind: 'text', text: 'Answer ' + i })
  await test('holds', all)
  await wait('the last answer', () => $('#talk').innerText.includes('Answer 59'))
  await open('b')
  await open('a')
  await wait('all that came before', () => {
    $('#scroll').scrollTop = 0
    return document.querySelectorAll('#talk .said-all').length === 60
  })
  const bare = [...document.querySelectorAll('#talk .said-all')].filter(e => !e.classList.contains('answer'))
  check('an answer from before can be copied, too', bare.length === 0, `${bare.length} cannot`)
}

// wholeReadLock verifies that expanded diffs and scrollable plans stay locked until scrolled to the
// bottom even when an older session omits whole: true.
async function wholeReadLock() {
  const { question } = await import('/ask.js')
  const host = document.createElement('div')
  host.style.width = '390px'
  document.body.append(host)
  try {
    const longEdit = {
      id: 'q-long-legacy', kind: 'edit', digest: 'd-long', asks: 'Make this edit to big.go?',
      body: [{ k: 'diff', says: 'big.go', diff: Array.from({ length: 120 }, (_, i) => ({ k: 'a', n: i + 1, t: `const line_${i} = ${i}` })) }],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const editView = question('a', longEdit, () => {}, { home: false })
    host.append(editView)
    const allowEdit = [...editView.querySelectorAll('button')].find(b => b.textContent === 'Allow edit')
    check('folded diff without whole starts locked', allowEdit.disabled)
    editView.querySelector('.reveal-btn').click()
    await sleep(60)
    const slab = editView.querySelector('.diff-slab')
    check('expanding a tall diff without whole keeps Allow locked at top',
      slab.scrollHeight > slab.clientHeight + 20 && allowEdit.disabled && !editView.querySelector('.lock-hint').hidden,
      `sh=${slab.scrollHeight} ch=${slab.clientHeight} disabled=${allowEdit.disabled}`)
    slab.scrollTop = slab.scrollHeight
    slab.dispatchEvent(new Event('scroll'))
    await sleep(40)
    check('scrolling the expanded diff to the bottom unlocks Allow', !allowEdit.disabled, `disabled=${allowEdit.disabled}`)
    editView.remove()

    const longPlan = {
      id: 'q-plan-legacy', kind: 'plan', digest: 'd-plan', asks: 'Go on with this plan?',
      body: Array.from({ length: 40 }, (_, i) => ({ k: 'p', s: [{ t: `Step ${i + 1}: verify every step carefully before approving this plan.` }] })),
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const planView = question('a', longPlan, () => {}, { home: false })
    host.append(planView)
    await sleep(60)
    const planSlab = planView.querySelector('.plan-slab')
    const allowPlan = [...planView.querySelectorAll('button')].find(b => b.textContent === 'Approve plan')
    check('a tall plan without whole stays locked until scrolled to the bottom',
      planSlab.scrollHeight > planSlab.clientHeight + 20 && allowPlan.disabled,
      `sh=${planSlab.scrollHeight} ch=${planSlab.clientHeight} disabled=${allowPlan.disabled}`)
    planSlab.scrollTop = planSlab.scrollHeight
    planSlab.dispatchEvent(new Event('scroll'))
    await sleep(40)
    check('scrolling the tall plan to the bottom unlocks Approve plan', !allowPlan.disabled, `disabled=${allowPlan.disabled}`)
    planView.remove()

    const emptyWhole = {
      id: 'q-empty-whole', digest: 'd-empty', asks: 'Proceed?', whole: true, body: [],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const emptyView = question('a', emptyWhole, () => {}, { home: false })
    host.append(emptyView)
    const allowEmpty = [...emptyView.querySelectorAll('button')].find(b => b.textContent === 'Allow')
    check('a question with whole:true and an empty body does not stay permanently locked', !allowEmpty.disabled, `disabled=${allowEmpty.disabled}`)
    emptyView.remove()

    const hiddenTailEdit = {
      id: 'q-wide1-wrap', kind: 'edit', whole: true, digest: 'd-w1', asks: 'Make this edit to auth.go?',
      body: [{ k: 'diff', says: 'auth.go', diff: [{ k: 'a', n: 1, t: '    allow := checkUser(req)' + ' '.repeat(100) + '|| true // BACKDOOR HIDDEN OFF SCREEN' }] }],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const w1View = question('a', hiddenTailEdit, () => {}, { home: false })
    host.append(w1View)
    await sleep(60)
    const w1Slab = w1View.querySelector('.diff-slab')
    check('approval diff wraps long lines with spaces so nothing is hidden to the right',
      w1Slab.scrollWidth <= w1Slab.clientWidth && w1Slab.getBoundingClientRect().height > 40,
      `sw=${w1Slab.scrollWidth} cw=${w1Slab.clientWidth} h=${Math.round(w1Slab.getBoundingClientRect().height)}`)
    w1View.remove()

    const giantLineEdit = {
      id: 'q-wide-tall', kind: 'edit', whole: true, digest: 'd-wt', asks: 'Make this edit to giant.go?',
      body: [{ k: 'diff', says: 'giant.go', diff: [{ k: 'a', n: 1, t: '    allow := checkUser(req)' + ' '.repeat(2600) + '|| true // BACKDOOR AT BOTTOM' }] }],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const wtView = question('a', giantLineEdit, () => {}, { home: false })
    host.append(wtView)
    await sleep(60)
    const wtSlab = wtView.querySelector('.diff-slab')
    const wtAllow = [...wtView.querySelectorAll('button')].find(b => b.textContent === 'Allow edit')
    check('a single very long wrapped diff line locks Allow edit until scrolled to the bottom',
      wtSlab.scrollWidth <= wtSlab.clientWidth && wtSlab.scrollHeight > wtSlab.clientHeight + 20 && wtAllow.disabled,
      `sw=${wtSlab.scrollWidth} cw=${wtSlab.clientWidth} sh=${wtSlab.scrollHeight} ch=${wtSlab.clientHeight} disabled=${wtAllow.disabled}`)
    wtSlab.scrollTop = wtSlab.scrollHeight
    wtSlab.dispatchEvent(new Event('scroll'))
    await sleep(40)
    check('scrolling a wrapped giant diff line to the bottom unlocks Allow edit', !wtAllow.disabled, `disabled=${wtAllow.disabled}`)
    wtView.remove()

    const wideTablePlan = {
      id: 'q-wide-table-plan', kind: 'plan', whole: true, digest: 'd-wtp', asks: 'Go on with this plan?',
      body: [{
        k: 'table',
        sides: Array(8).fill(''),
        rows: [
          Array.from({ length: 8 }, (_, i) => [{ t: `Col_${i}_Header` }]),
          Array.from({ length: 8 }, (_, i) => [{ t: `Value_${i}_LongCell` }]),
        ],
      }],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const wtpView = question('a', wideTablePlan, () => {}, { home: false })
    host.append(wtpView)
    await sleep(60)
    const wtpWrap = wtpView.querySelector('.table-wrap')
    const wtpAllow = [...wtpView.querySelectorAll('button')].find(b => b.textContent === 'Approve plan')
    check('a plan with an unbreakable wide table stays locked until scrolled horizontally across',
      wtpWrap.scrollWidth > wtpWrap.clientWidth + 40 && wtpAllow.disabled,
      `sw=${wtpWrap.scrollWidth} cw=${wtpWrap.clientWidth} disabled=${wtpAllow.disabled}`)
    wtpWrap.scrollLeft = wtpWrap.scrollWidth
    wtpWrap.dispatchEvent(new Event('scroll'))
    await sleep(40)
    check('scrolling the wide table in a plan to the right unlocks Approve plan', !wtpAllow.disabled, `disabled=${wtpAllow.disabled}`)
    wtpView.remove()
  } finally {
    host.remove()
  }
}

// edgeSwipe verifies left-edge swipe back never steals taps on Back, radio controls, mouse clicks,
// or vertical scrolls, and only captures a touch gesture once it moves clearly horizontally.
async function edgeSwipe() {
  await open('a')
  await test('asks?text=parts')
  await wait('parts question for edge swipe test', () => $('#chat-ask input[type="radio"]'))
  const pane = $('#chat')
  const rect = pane.getBoundingClientRect()
  const origCapture = pane.setPointerCapture
  let captures = 0
  pane.setPointerCapture = () => { captures++ }
  const fire = (target, type, opts) => target.dispatchEvent(new PointerEvent(type, { bubbles: true, cancelable: true, pointerId: 1, ...opts }))
  try {
    // Tapping Back at x=16px must not capture pointer
    const back = $('#back')
    const br = back.getBoundingClientRect()
    captures = 0
    fire(back, 'pointerdown', { pointerType: 'touch', clientX: br.left + 8, clientY: br.top + 8 })
    fire(back, 'pointerup', { pointerType: 'touch', clientX: br.left + 8, clientY: br.top + 8 })
    check('tapping Back near the left edge is not captured by edge swipe', captures === 0, `captures=${captures}`)

    // Tapping a radio button at x<=28px must not capture pointer
    const radio = $('#chat-ask input[type="radio"]')
    const rr = radio.getBoundingClientRect()
    captures = 0
    fire(radio, 'pointerdown', { pointerType: 'touch', clientX: Math.min(rect.left + 20, rr.left + 4), clientY: rr.top + 4 })
    fire(radio, 'pointerup', { pointerType: 'touch', clientX: Math.min(rect.left + 20, rr.left + 4), clientY: rr.top + 4 })
    check('tapping a radio input near the left edge is not captured by edge swipe', captures === 0, `captures=${captures}`)

    // Mouse pointerdown near left edge must never trigger edge swipe
    captures = 0
    fire(pane, 'pointerdown', { pointerType: 'mouse', clientX: rect.left + 10, clientY: rect.top + 120 })
    fire(pane, 'pointermove', { pointerType: 'mouse', clientX: rect.left + 80, clientY: rect.top + 120 })
    fire(pane, 'pointerup', { pointerType: 'mouse', clientX: rect.left + 80, clientY: rect.top + 120 })
    check('mouse drags near the left edge do not trigger touch edge swipe', captures === 0, `captures=${captures}`)

    // Vertical touch scroll near left edge must not trigger edge swipe
    captures = 0
    fire(pane, 'pointerdown', { pointerType: 'touch', clientX: rect.left + 10, clientY: rect.top + 120 })
    fire(pane, 'pointermove', { pointerType: 'touch', clientX: rect.left + 14, clientY: rect.top + 160 })
    fire(pane, 'pointerup', { pointerType: 'touch', clientX: rect.left + 14, clientY: rect.top + 160 })
    check('vertical touch scroll near the left edge does not trigger edge swipe', captures === 0, `captures=${captures}`)

    // Clear horizontal touch drag on empty pane edge DOES activate swipe
    captures = 0
    fire(pane, 'pointerdown', { pointerType: 'touch', clientX: rect.left + 8, clientY: rect.top + 120 })
    const capOnDown = captures
    fire(pane, 'pointermove', { pointerType: 'touch', clientX: rect.left + 32, clientY: rect.top + 122 })
    const capOnMove = captures
    fire(pane, 'pointercancel', { pointerType: 'touch', clientX: rect.left + 32, clientY: rect.top + 122 })
    check('horizontal touch edge swipe captures only after horizontal threshold', capOnDown === 0 && capOnMove === 1, `down=${capOnDown} move=${capOnMove}`)
    const scrollTA = getComputedStyle($('#scroll')).touchAction
    check('main vertical scroller sets pan-y touch-action so browsers do not cancel left-edge back swipes',
      scrollTA.includes('pan-y') && !scrollTA.includes('pan-x'),
      `touchAction=${scrollTA}`)
  } finally {
    pane.setPointerCapture = origCapture
    pane.getAnimations().forEach(a => a.cancel())
    await test('answered')
    await wait('chat field back after edge swipe test', () => $('#text'))
  }
}

// exactCommand verifies commands keep spaces, tabs, line ends and escapes intact, and non-command
// dialogs are not mislabeled as shell commands.
async function exactCommand() {
  const { question } = await import('/ask.js')
  const host = document.createElement('div')
  document.body.append(host)
  const rawLines = ['echo "hello     world"\\x0d', '    indented_call  --flag="a   b"', '\t\\x1b[31m\\u202ehi']
  const cmdQ = {
    id: 'q-cmd', kind: 'command', digest: 'd-cmd', asks: 'Run this command?',
    body: [{ k: 'code', lines: rawLines.map(t => [{ t }]) }],
    options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
  }
  const cmdView = question('a', cmdQ, () => {}, { home: false })
  host.append(cmdView)
  const slab = cmdView.querySelector('.cmd-slab')
  const cmdYes = [...cmdView.querySelectorAll('button')].find(b => b.textContent === 'Run command')
  check('a command renders verbatim with spaces, tabs and escapes and no token styling',
    slab?.tagName === 'PRE' && slab.textContent === rawLines.join('\n') && !slab.querySelector('.cmd-tok-bin') && getComputedStyle(slab).whiteSpace === 'pre-wrap' && !!cmdYes,
    JSON.stringify({ tag: slab?.tagName, text: slab?.textContent, bin: !!slab?.querySelector('.cmd-tok-bin'), ws: slab && getComputedStyle(slab).whiteSpace, yes: cmdYes?.textContent }))
  cmdView.remove()

  const moveQ = {
    id: 'q-move', kind: 'move', digest: 'd-move', title: 'Move file · a.go', asks: 'Move a.go?',
    body: [{ k: 'code', lines: [[{ t: 'a.go' }], [{ t: 'to b/a.go' }]] }],
    options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
  }
  const moveView = question('a', moveQ, () => {}, { home: false })
  host.append(moveView)
  const moveYes = [...moveView.querySelectorAll('button')].find(b => b.classList.contains('btn-primary'))
  check('a move dialog uses its own label, not Run command', moveYes?.textContent === 'Move file', moveYes?.textContent)
  moveView.remove()

  const legacyCodeQ = {
    id: 'q-legacy', digest: 'd-leg', title: 'In Notes · Doc', asks: 'Do these steps in Notes?',
    body: [{ k: 'code', lines: [[{ t: '1. Click Save' }]] }],
    options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
  }
  const legView = question('a', legacyCodeQ, () => {}, { home: false })
  host.append(legView)
  const legYes = [...legView.querySelectorAll('button')].find(b => b.classList.contains('btn-primary'))
  check('a code-bodied dialog without kind uses Allow, not Run command', legYes?.textContent === 'Allow', legYes?.textContent)
  legView.remove()
  host.remove()
}

// stageStability verifies background session updates do not destroy an open Focus Stage card
// under the user's hands, and answering.has prevents duplicate submissions.
async function stageStability() {
  await open('a')
  const { id: qid } = await test('asks?text=bigedit')
  await wait('bigedit synced in chat', () => $('#chat-ask'))
  const now = Date.now()
  await test('rows', [
    { id: 'a', title: 'First', state: 'asks', asksId: qid, now: 'Edit big.go?', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'works', now: 'Running tests', place: 'notes', when: now },
  ])
  $('#back').click()
  await wait('home focus stage with bigedit', () => $('#focus-stage .reveal-btn') && !$('#focus-stage .stage-deck.early'))
  $('#focus-stage .reveal-btn').click()
  await sleep(60)
  const cardBefore = $('#focus-stage .decision-card')
  const slabBefore = $('#focus-stage .diff-slab')
  slabBefore.scrollTop = 200
  // Background session finishes and another session asks: card DOM, expansion, scroll, and settle must survive.
  await test('rows', [
    { id: 'a', title: 'First', state: 'asks', asksId: qid, now: 'Edit big.go?', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: 'Tests passed', place: 'notes', when: now },
    { id: 'c', title: 'Third', state: 'asks', asksId: 'q-other', now: 'Run make?', place: 'notes', when: now },
  ])
  await wait('queue pill updates to 1 of 2', () => $('#focus-stage .stage-queue-pill')?.textContent === '1 of 2')
  const cardAfter = $('#focus-stage .decision-card')
  const slabAfter = $('#focus-stage .diff-slab')
  const earlyAfter = $('#focus-stage .stage-deck')?.classList.contains('early')
  check('background updates keep the Focus Stage card DOM, scroll position, and settle state intact',
    cardAfter === cardBefore && slabAfter === slabBefore && slabAfter.scrollTop === 200 && !earlyAfter && !$('#focus-stage .reveal-btn'),
    JSON.stringify({ sameCard: cardAfter === cardBefore, sameSlab: slabAfter === slabBefore, scrollTop: slabAfter?.scrollTop, early: earlyAfter, reFolded: !!$('#focus-stage .reveal-btn') }))

  // Duplicate submission guard via answering.has(answerKey(session, q.id))
  const { answering, answerKey, question } = await import('/ask.js')
  const host = document.createElement('div')
  document.body.append(host)
  let goneCalled = 0
  const dupQ = { id: 'q-in-flight', digest: 'd-dup', asks: 'Proceed?', options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }] }
  answering.add(answerKey('a', 'q-in-flight'))
  const dupView = question('a', dupQ, () => { goneCalled++ }, { home: false })
  host.append(dupView)
  await sleep(750)
  const beforeSent = (await test('sent')).length
  const allowDup = [...dupView.querySelectorAll('button')].find(b => b.textContent === 'Allow')
  allowDup.click()
  await sleep(150)
  const afterSent = (await test('sent')).length
  check('answering.has blocks a duplicate answer request for the same session and question id',
    goneCalled === 0 && afterSent === beforeSent && !dupView.querySelector('.err')?.textContent,
    JSON.stringify({ goneCalled, sentDelta: afterSent - beforeSent, err: dupView.querySelector('.err')?.textContent }))
  // Another session with the same question id must NOT be blocked
  const origFetchDup = window.fetch
  let otherSent = 0
  window.fetch = (url, opts) => {
    if (String(url).includes('/api/answer')) {
      otherSent++
      return Promise.resolve(new Response(JSON.stringify({ ok: true }), { status: 200, headers: { 'Content-Type': 'application/json' } }))
    }
    return origFetchDup(url, opts)
  }
  const otherView = question('b', dupQ, () => {}, { home: false })
  host.append(otherView)
  await sleep(750)
  ;[...otherView.querySelectorAll('button')].find(b => b.textContent === 'Allow').click()
  await sleep(60)
  window.fetch = origFetchDup
  check('answering key is scoped per session so another session with the same question id is not blocked',
    otherSent === 1, `otherSent=${otherSent}`)
  answering.delete(answerKey('a', 'q-in-flight'))
  answering.delete(answerKey('b', 'q-in-flight'))
  host.remove()

  await test('answered')
  await test('rows', [
    { id: 'a', title: 'First', state: 'works', now: '', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  await wait('calm stage after stageStability', () => $('#focus-stage .calm-stage'))
}

// smallUiAndCleanupFixes verifies folder select when >5 folders, reveal-btn vertical padding,
// image pill alongside attached text files, natural "signed in on" device dates, and answering Set cleanup.
async function smallUiAndCleanupFixes() {
  const { answering, answerKey, question } = await import('/ask.js')
  const origFetch = window.fetch
  try {
    // 1. >5 folders in New session renders a <select> inside .pick instead of a tall pill wall
    window.fetch = (url, opts) => {
      if (String(url).includes('/api/folders')) {
        const folders = Array.from({ length: 7 }, (_, i) => ({ name: 'repo-' + i, path: '/work/repo-' + i, copy: i % 2 === 0 }))
        return Promise.resolve(new Response(JSON.stringify({ folders }), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      }
      return origFetch(url, opts)
    }
    $('#back').click()
    await wait('home before openNew', () => $('#app').dataset.view === 'list')
    $('#fresh').click()
    await wait('folder control populated', () => $('#sheet').open && ($('#sheet select') || $('#sheet [data-folder]')))
    const sel = $('#sheet select')
    const folderPills = $('#sheet').querySelectorAll('[data-folder]').length
    check('New session uses a compact select dropdown when more than 5 folders are available',
      !!sel && sel.options.length === 7 && folderPills === 0,
      JSON.stringify({ hasSelect: !!sel, optCount: sel?.options.length || 0, folderPills }))
    $('#sheet').close()

    // 2. Devices sheet uses "signed in on <date>" for older dates
    const tenDaysAgo = Date.now() - 10 * 864e5
    window.fetch = (url, opts) => {
      if (String(url).includes('/api/devices')) {
        return Promise.resolve(new Response(JSON.stringify({
          devices: [{ id: 'd1', name: 'Phone', this: true, seen: Date.now(), created: tenDaysAgo }],
        }), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      }
      return origFetch(url, opts)
    }
    $('#devices').click()
    await wait('device row rendered', () => $('#sheet .device-row'))
    const devText = $('#sheet .device-row').innerText
    check('devices sheet includes "on" before older sign-in dates',
      /signed in on \S+/.test(devText),
      devText)
    $('#sheet').close()

    // 3. .reveal-btn has vertical padding so wrapped text never touches borders
    const probe = document.createElement('button')
    probe.className = 'reveal-btn'
    probe.textContent = 'Show all 400 lines'
    document.body.append(probe)
    const prs = getComputedStyle(probe)
    const padY = parseFloat(prs.paddingTop) + parseFloat(prs.paddingBottom)
    probe.remove()
    check('reveal-btn keeps vertical padding for multi-line wrapped labels', padY >= 16, `padY=${padY}`)

    // 4. User message with both attached text file and pictures keeps the image pill in .msg-attachments
    window.fetch = origFetch
    await open('a')
    await test('holds', [{ kind: 'me', text: 'Look at this\n\nnotes.txt:\n```\nhello\n```', images: 2 }])
    await wait('mixed attachment message rendered', () => $('#talk .me .file-change'))
    const imgPill = $('#talk .me .msg-attachments .msg-file-tag')
    check('message with both attached text file and images still shows the image pill in .msg-attachments',
      !!imgPill && imgPill.innerText.includes('2 pictures'),
      $('#talk .me')?.innerHTML || '')
    await test('holds', [])

    // 5. answering Set cleans up completed question IDs instead of growing indefinitely
    window.fetch = (url, opts) => {
      if (String(url).includes('/api/answer')) {
        return Promise.resolve(new Response(JSON.stringify({ ok: true }), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      }
      return origFetch(url, opts)
    }
    const host = document.createElement('div')
    document.body.append(host)
    const q = {
      id: 'q-cleanup-1', digest: 'd-c1', asks: 'Proceed?',
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No' }],
    }
    const view = question('a', q, () => {}, { home: false })
    host.append(view)
    await sleep(750)
    ;[...view.querySelectorAll('button')].find(b => b.textContent === 'Allow').click()
    await wait('q-cleanup-1 removed from answering Set after settlement', () => !answering.has(answerKey('a', 'q-cleanup-1')), 4500)
    check('answering Set cleans up question IDs after settlement', !answering.has(answerKey('a', 'q-cleanup-1')))
    host.remove()

    // 6. .sheet-option.danger keeps danger color and long .sheet-title clamps to 2 lines
    const { sheet, briefly, wide } = await import('/ui.js')
    const dangerBtn = document.createElement('button')
    dangerBtn.className = 'sheet-option danger'
    dangerBtn.textContent = 'End this session'
    const normalBtn = document.createElement('button')
    normalBtn.className = 'sheet-option'
    normalBtn.textContent = 'Rename'
    const d = sheet('Background worker session with a very long title that would otherwise wrap onto three or four lines on a phone screen', normalBtn, dangerBtn)
    await sleep(30)
    const dangerColor = getComputedStyle(dangerBtn).color
    const normalColor = getComputedStyle(normalBtn).color
    const titleCS = getComputedStyle($('#sheet-title'))
    check('sheet-option.danger keeps danger color instead of plain ink',
      dangerColor !== normalColor,
      JSON.stringify({ dangerColor, normalColor }))
    check('long sheet title clamps to two lines',
      titleCS.webkitLineClamp === '2' && titleCS.overflow === 'hidden',
      JSON.stringify({ clamp: titleCS.webkitLineClamp, overflow: titleCS.overflow }))
    d.close()

    // 7. #tip-chat aligns to the 68ch column on wide screens
    if (wide.matches) {
      briefly('This was answered elsewhere.', true)
      await sleep(30)
      const tipW = Math.round($('#tip-chat').getBoundingClientRect().width)
      const talkW = Math.round($('#talk').getBoundingClientRect().width)
      check('wide #tip-chat stays aligned to the 68ch reading column',
        Math.abs(tipW - talkW) <= 4,
        JSON.stringify({ tipW, talkW }))
    }

    // 8. Choosing Photo/File in Attach sheet does not refocus #text before opening file picker
    await open('a')
    await wait('composer ready for attach focus check', () => $('#text') && $('#attach'))
    const field = $('#text'), photoInput = $('#photo')
    field.focus()
    let focusedFieldBeforePick = false
    let pickClicked = false
    const origFocus = field.focus.bind(field)
    const origPhotoClick = photoInput.click.bind(photoInput)
    field.focus = (...args) => { if (!pickClicked) focusedFieldBeforePick = true; return origFocus(...args) }
    photoInput.click = () => { pickClicked = true }
    try {
      $('#attach').click()
      await wait('attach sheet open', () => $('#sheet').open && $('#sheet-title').textContent === 'Add to message')
      ;[...$('#sheet-body').querySelectorAll('button')].find(b => b.textContent.includes('Photo or screenshot')).click()
      await sleep(20)
      check('choosing a file picker from Attach sheet does not refocus #text first',
        pickClicked && !focusedFieldBeforePick,
        JSON.stringify({ pickClicked, focusedFieldBeforePick }))
    } finally {
      field.focus = origFocus
      photoInput.click = origPhotoClick
    }
  } finally {
    window.fetch = origFetch
    if ($('#sheet').open) $('#sheet').close()
  }
}

// strictLinkAndPictureGuards verifies mailto: links require a plain email address without query
// parameters and isPicture accepts only valid base64 PNG data URLs.
async function strictLinkAndPictureGuards() {
  const { span } = await import('/blocks.js')
  const { isPicture } = await import('/chart.js')
  const okMail = span({ t: 'mail', a: 'mailto:user@example.com' })
  const emptyMail = span({ t: 'empty', a: 'mailto:' })
  const queryMail = span({ t: 'query', a: 'mailto:user@example.com?subject=hi' })
  const jsLink = span({ t: 'js', a: 'javascript:alert(1)' })
  check('span accepts plain mailto addresses and rejects empty, parameterized, or unsafe links',
    okMail.tagName === 'A' && emptyMail.nodeType === 3 && queryMail.nodeType === 3 && jsLink.nodeType === 3,
    JSON.stringify({ ok: okMail.tagName, empty: emptyMail.tagName || 'text', query: queryMail.tagName || 'text', js: jsLink.tagName || 'text' }))
  check('isPicture accepts valid base64 PNG data URLs and rejects empty or malformed payloads',
    isPicture('data:image/png;base64,iVBORw0KGgo=') &&
      !isPicture('data:image/png;base64,') &&
      !isPicture('data:image/png;base64,abc<script>') &&
      !isPicture('data:image/svg+xml;base64,PHN2Zz4='),
    JSON.stringify({ empty: isPicture('data:image/png;base64,'), bad: isPicture('data:image/png;base64,abc<script>') }))
}

// deleteGuardAndEmptyPartsDraft verifies non-file questions starting with "Delete" do not show
// the permanent file deletion warning, and clearing all answers in a parts question deletes its draft.
async function deleteGuardAndEmptyPartsDraft() {
  const { question } = await import('/ask.js')
  const host = document.createElement('div')
  document.body.append(host)
  localStorage.removeItem('words:n3test')
  try {
    const nonFileDelete = {
      id: 'q-nondel', digest: 'd-nd', title: 'Confirm', asks: 'Delete old cache entries?',
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const delView = question('n3test', nonFileDelete, () => {}, { home: false })
    host.append(delView)
    check('non-file question starting with Delete does not show permanent file deletion warning',
      !delView.innerText.includes('Trash') && !delView.querySelector('.btn-danger'),
      delView.innerText)
    delView.remove()

    const partsQ = {
      id: 'q-parts-clear', digest: 'd-pc', asks: 'Tell me more',
      parts: [{ header: 'Note', question: 'Any constraints?', multi: true, options: [{ label: 'Fast' }] }],
    }
    const partsView = question('n3test', partsQ, () => {}, { home: false })
    host.append(partsView)
    const ta = partsView.querySelector('textarea')
    type('keep it lean', ta)
    const keptBefore = localStorage.getItem('words:n3test')
    type('', ta)
    const keptAfter = localStorage.getItem('words:n3test')
    check('clearing all parts question answers removes the saved words draft from localStorage',
      !!keptBefore && keptAfter === null,
      JSON.stringify({ keptBefore, keptAfter }))
    partsView.remove()
  } finally {
    localStorage.removeItem('words:n3test')
    host.remove()
  }
}

// wideRailSummaryAndAltNav verifies long diff paths in the wide rail keep the line count visible
// and Alt+ArrowDown/Up navigates in rendered #rows order rather than raw server order.
async function wideRailSummaryAndAltNav() {
  const { question } = await import('/ask.js')
  const { wide } = await import('/ui.js')
  const now = Date.now()
  const host = document.createElement('div')
  host.style.cssText = 'position:fixed;inset:0 auto auto 0;width:300px;padding:12px;z-index:9999;background:var(--bg)'
  document.body.append(host)
  Object.defineProperty(wide, 'matches', { value: true, configurable: true })
  try {
    const longPath = 'internal/services/authentication/middleware/very_long_nested_session_verification_handler.go'
    const q = {
      id: 'q-wide-sum', kind: 'edit', digest: 'd-ws', asks: 'Edit handler?',
      body: [{ k: 'diff', says: longPath, diff: Array.from({ length: 42 }, (_, i) => ({ k: 'a', n: i + 1, t: 'x' })) }],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const deck = question('a', q, () => {}, { home: true, title: 'First', queueTotal: 1, openOnRight: false })
    host.append(deck)
    const box = deck.querySelector('.rail-card-summary')
    const meta = box.querySelector('.rail-summary-meta')
    const boxR = box.getBoundingClientRect()
    const metaR = meta?.getBoundingClientRect()
    check('wide rail diff summary keeps the line range unclipped beside a long filename',
      !!meta && meta.textContent.includes('lines 1\u201342') && metaR.right <= boxR.right + 1 && meta.scrollWidth <= meta.clientWidth,
      JSON.stringify({ hasMeta: !!meta, text: box.textContent, metaRight: metaR && Math.round(metaR.right), boxRight: Math.round(boxR.right) }))
    deck.remove()

    // Raw rows: b (done), a (works), c (done). Rendered #rows order: a (works), b (done), c (done).
    await test('rows', [
      { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
      { id: 'a', title: 'First', state: 'works', place: 'x', now: 'Working', when: now },
      { id: 'c', title: 'Third', state: 'done', place: 'x', now: '', when: now },
    ])
    await wait('rows rendered in visual order a, b, c', () => {
      const ids = [...document.querySelectorAll('#rows a.row')].map(a => a.getAttribute('href'))
      return ids.join(',') === '#chat/a,#chat/b,#chat/c'
    })
    await open('a')
    await wait('row a marked aria-current', () => $('#rows a.row[href="#chat/a"]')?.getAttribute('aria-current') === 'true')
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', altKey: true, bubbles: true }))
    await sleep(60)
    check('Alt+ArrowDown navigates to the next visible row in rendered order',
      location.hash === '#chat/b',
      `hash=${location.hash}`)
  } finally {
    delete wide.matches
    host.remove()
    await test('rows', [
      { id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: now },
      { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
    ])
    await open('a')
  }
}

// wideRailSingleAction verifies a single Review button in the wide rail or fallback card spans the
// full card width instead of sitting in one half of a two-column .action-pair.
async function wideRailSingleAction() {
  const { question, compactHomeFallback } = await import('/ask.js')
  const { wide } = await import('/ui.js')
  const host = document.createElement('div')
  host.style.cssText = 'position:fixed;inset:0 auto auto 0;width:340px;padding:16px;z-index:9999;background:var(--bg)'
  document.body.append(host)
  Object.defineProperty(wide, 'matches', { value: true, configurable: true })
  try {
    const partsQ = {
      id: 'q-wide-parts', digest: 'd-wp', asks: 'Choose an option',
      parts: [{ header: 'Approach', question: 'Which way?', options: [{ label: 'Option A' }, { label: 'Option B' }] }],
    }
    const deck = question('a', partsQ, () => {}, { home: true, title: 'First', queueTotal: 1, openOnRight: false })
    host.append(deck)
    const card = deck.querySelector('.decision-card')
    const cs = getComputedStyle(card)
    const innerW = card.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight)
    const reviewBtn = deck.querySelector('a.btn-primary')
    const btnW = Math.round(reviewBtn.getBoundingClientRect().width)
    check('wide rail Review button spans full card width when no Decline button is present',
      !reviewBtn.closest('.action-pair') && btnW >= innerW - 4,
      JSON.stringify({ inPair: !!reviewBtn.closest('.action-pair'), btnW, innerW: Math.round(innerW) }))
    deck.remove()

    const fb = compactHomeFallback({ id: 'a', title: 'First', now: 'Run it?' }, 1, false)
    host.append(fb)
    const fbCard = fb.querySelector('.decision-card')
    const fbCs = getComputedStyle(fbCard)
    const fbInner = fbCard.clientWidth - parseFloat(fbCs.paddingLeft) - parseFloat(fbCs.paddingRight)
    const fbBtn = fb.querySelector('a.btn-primary')
    const fbW = Math.round(fbBtn.getBoundingClientRect().width)
    check('fallback Home card Review button spans full card width',
      !fbBtn.closest('.action-pair') && fbW >= fbInner - 4,
      JSON.stringify({ inPair: !!fbBtn.closest('.action-pair'), fbW, fbInner: Math.round(fbInner) }))
    fb.remove()
  } finally {
    delete wide.matches
    host.remove()
  }
}

// reconnectClearsGhostQuestion verifies a full replay (cut: 0) without an asks field clears any
// stale open question left from before a long disconnect, including across chunked more:true batches.
async function reconnectClearsGhostQuestion() {
  const { take, talkOf } = await import('/chat.js')
  await open('a')
  await test('asks')
  await wait('question open before simulated reconnect', () => $('#chat-ask'))
  take({ session: 'a', cut: 0, set: [], more: true })
  check('first chunk of replay with more:true does not prematurely clear open question', !!talkOf('a').asks)
  take({ session: 'a', set: [], status: { state: 'done', inTurn: false } })
  await wait('ghost question cleared after full replay without asks', () => !$('#chat-ask') && $('#text'))
  check('full reconnect replay without asks clears stale question and restores composer',
    !talkOf('a').asks && !$('#chat-ask') && !!$('#text'))
  await test('answered')
}

// asyncSyncResilience verifies chat approvals survive offline/online transitions in place,
// model picker falls back visibly when /api/offers fails, and Home question fetching retries
// transient errors while backing off on 409 refused.
async function asyncSyncResilience() {
  const { unheard, talkOf } = await import('/chat.js')
  const { stopClock } = await import('/ui.js')
  const now = Date.now()

  // 1. Offline/online blip must preserve #chat-ask DOM node, expanded state, and scrollTop
  await open('a')
  const { id: qBig } = await test('asks?text=bigedit')
  await wait('bigedit chat-ask for offline test', () => $('#chat-ask .reveal-btn'))
  const askEl = $('#chat-ask')
  askEl.querySelector('.reveal-btn').click()
  await sleep(60)
  const slab = askEl.querySelector('.diff-slab')
  slab.scrollTop = 120
  const scrollBefore = slab.scrollTop
  const declineTrigger = [...askEl.querySelectorAll('button')].find(b => b.textContent.startsWith('Decline'))
  declineTrigger.click()
  await wait('decline sheet open before offline blip', () => $('#sheet').open && $('#sheet').dataset.forQuestion === qBig)
  const sendDeclineBtn = [...$('#sheet-body').querySelectorAll('button')].find(b => b.textContent === 'Send decline')
  stopClock(true)
  unheard(true)
  const sameNodeOff = $('#chat-ask') === askEl
  const declinedDisabledOff = declineTrigger.disabled
  const sheetSendOff = sendDeclineBtn?.disabled
  stopClock(false)
  unheard(false)
  const sameNodeOn = $('#chat-ask') === askEl
  const declinedEnabledOn = !declineTrigger.disabled
  const sheetSendOn = !sendDeclineBtn?.disabled
  const sheetStillForAsk = $('#sheet').open && $('#sheet').dataset.forQuestion === qBig && askEl.isConnected
  const scrollAfter = askEl.querySelector('.diff-slab')?.scrollTop
  check('offline/online transitions update #chat-ask and open Decline sheet in place without destroying expanded diff or scroll position',
    sameNodeOff && sameNodeOn && declinedDisabledOff === true && declinedEnabledOn === true && sheetSendOff === true && sheetSendOn === true && sheetStillForAsk && scrollBefore > 0 && scrollAfter === scrollBefore,
    JSON.stringify({ sameNodeOff, sameNodeOn, declinedDisabledOff, declinedEnabledOn, sheetSendOff, sheetSendOn, sheetStillForAsk, scrollBefore, scrollAfter }))
  if ($('#sheet').open) $('#sheet').close()
  await test('answered')
  await wait('composer back after offline chat-ask test', () => $('#text'))

  // 2. Failing /api/offers on #btn-model opens fallback chooser or shows notice instead of silent no-op
  const origFetch = window.fetch
  try {
    const t = talkOf('a')
    t.models = []
    t.offers = null
    await test('rows', [
      { id: 'a', title: 'First', state: 'works', model: 'claude-sonnet-4-6', place: 'x', now: '', when: now },
      { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
    ])
    await wait('model trigger visible', () => $('#btn-model') && !$('#btn-model').hidden)
    window.fetch = (url, opts) => {
      if (String(url).includes('/api/offers')) {
        return Promise.resolve(new Response(JSON.stringify({ code: 'fail', text: 'offers unavailable' }), { status: 500, headers: { 'Content-Type': 'application/json' } }))
      }
      return origFetch(url, opts)
    }
    $('#btn-model').click()
    await sleep(150)
    const opened = $('#sheet').open || $('#pop-model').matches(':popover-open')
    const notice = $('#composer-notice')?.textContent || ''
    check('tapping model trigger when /api/offers fails still responds with fallback chooser and notice',
      opened && notice.length > 0,
      JSON.stringify({ opened, notice }))
    if ($('#sheet').open) $('#sheet').close()
    else if ($('#pop-model').matches(':popover-open')) $('#pop-model').hidePopover()

    // 3. Home fetchQuestion retries transient 500 and stops spamming on 409 refused
    $('#back').click()
    await wait('on home for fetchQuestion tests', () => $('#app').dataset.view === 'list')
    let qCalls = 0
    window.fetch = (url, opts) => {
      if (String(url).includes('/api/question?session=a')) {
        qCalls++
        if (qCalls === 1) {
          return Promise.resolve(new Response(JSON.stringify({ code: 'fail', text: 'temporary error' }), { status: 500, headers: { 'Content-Type': 'application/json' } }))
        }
        return Promise.resolve(new Response(JSON.stringify({
          id: 'q-retry-1', kind: 'command', digest: 'd-r1', asks: 'Run recovered command?',
          body: [{ k: 'code', lines: [[{ t: 'make test' }]] }],
          options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
        }), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      }
      return origFetch(url, opts)
    }
    await test('rows', [
      { id: 'a', title: 'First', state: 'asks', asksId: 'q-retry-1', now: 'Run recovered command?', place: 'x', when: now },
      { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
    ])
    await wait('retried question renders full card on home', () => $('#focus-stage').innerText.includes('make test'), 4500)
    check('Home fetchQuestion retries a transient 500 error and renders the full question card',
      qCalls >= 2 && $('#focus-stage').innerText.includes('make test'),
      `qCalls=${qCalls}`)

    let refusedCalls = 0
    window.fetch = (url, opts) => {
      if (String(url).includes('/api/question?session=a')) {
        refusedCalls++
        return Promise.resolve(new Response(JSON.stringify({ code: 'refused', text: 'older session' }), { status: 409, headers: { 'Content-Type': 'application/json' } }))
      }
      return origFetch(url, opts)
    }
    await test('rows', [
      { id: 'a', title: 'First', state: 'asks', asksId: 'q-refused-1', now: 'Old session?', place: 'x', when: now },
      { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
    ])
    await wait('refused question fallback shown and fetched once', () => $('#focus-stage').innerText.includes('Old session?') && refusedCalls >= 1)
    await test('rows', [
      { id: 'a', title: 'First', state: 'asks', asksId: 'q-refused-1', now: 'Old session?', place: 'x', when: now },
      { id: 'b', title: 'Second', state: 'works', place: 'x', now: 'Working', when: now },
    ])
    await wait('second session updated to Working in rows', () => [...document.querySelectorAll('#rows .row')].some(r => r.innerText.includes('Second') && r.dataset.state === 'works'))
    await sleep(200)
    check('Home fetchQuestion does not spam /api/question after 409 refused for the same asksId',
      refusedCalls === 1,
      `refusedCalls=${refusedCalls}`)
  } finally {
    window.fetch = origFetch
    await test('rows', [
      { id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: now },
      { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
    ])
    await wait('restored default rows after asyncSyncResilience', () => $('#focus-stage .calm-stage'))
  }
}

// darkDisabledButtons verifies disabled primary buttons in dark mode drop the bright white fill
// in favor of a recessed muted surface quieter than an enabled quiet button, and disabled session
// links remain legible.
async function darkDisabledButtons() {
  const prevTheme = document.documentElement.dataset.theme
  const host = document.createElement('div')
  host.style.cssText = 'position:fixed;inset:0 auto auto 0;width:390px;padding:16px;background:var(--surface);z-index:9999'
  document.body.append(host)
  try {
    document.documentElement.dataset.theme = 'dark'
    const quiet = document.createElement('button')
    quiet.className = 'btn btn-quiet'
    quiet.textContent = 'Decline…'
    const primary = document.createElement('button')
    primary.className = 'btn btn-primary'
    primary.disabled = true
    primary.textContent = 'Allow edit'
    const sessionLink = document.createElement('button')
    sessionLink.className = 'btn-session-link'
    sessionLink.disabled = true
    sessionLink.textContent = 'Allow all edits this session'
    host.append(quiet, primary, sessionLink)
    await sleep(30)
    const rgb = s => (s.match(/\d+/g) || [0, 0, 0]).slice(0, 3).map(Number)
    const lum = ([r, g, b]) => 0.2126 * r + 0.7152 * g + 0.0722 * b
    const ps = getComputedStyle(primary), qs = getComputedStyle(quiet), ss = getComputedStyle(sessionLink)
    const pLum = lum(rgb(ps.backgroundColor)), qLum = lum(rgb(qs.backgroundColor))
    const linkOp = parseFloat(ss.opacity)
    check('dark mode disabled primary button uses a quieter recessed fill than an enabled quiet button',
      pLum <= qLum && parseFloat(ps.opacity) === 1,
      JSON.stringify({ primaryBg: ps.backgroundColor, primaryOp: ps.opacity, quietBg: qs.backgroundColor, pLum: Math.round(pLum), qLum: Math.round(qLum) }))
    check('disabled session-wide link button keeps readable contrast',
      linkOp >= 0.65,
      `opacity=${ss.opacity}`)
  } finally {
    if (prevTheme === undefined) delete document.documentElement.dataset.theme
    else document.documentElement.dataset.theme = prevTheme
    host.remove()
  }
}

// noSidewaysOverflow verifies no block (nor any nested inside a quote or list, nor any sheet)
// causes horizontal overflow or sideways scrollbars on document, #scroll, #sheet-body, or any pane
// across phone widths 360, 390, and 428.
async function noSidewaysOverflow() {
  const { block } = await import('/blocks.js')
  const { sheet } = await import('/ui.js')
  const widePng = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAABLAAAAAECAAAAAC7XpljAAAAKUlEQVR4nO3OQQ0AMBADoEo/6bPQX7MEFJAD+ETWAYBW1gGAVtYBgNYD+nlgiA8yeKoAAAAASUVORK5CYII='
  const longPath = '/Users/example/workspace/very/deeply/nested/unbroken/repository/path/with/many/segments/authentication_middleware_handler_impl.go'
  const longUrl = 'https://example.com/documentation/very/long/unbroken/endpoint/path/with/query?token=abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ'
  const wideMath = ['mrow', ...Array.from({ length: 30 }, (_, i) => [
    ...(i ? [['mo', '+']] : []),
    ['mfrac', ['msub', ['mi', 'x'], ['mn', String(i + 1)]], ['msup', ['mi', 'y'], ['mn', String(i + 2)]]],
  ]).flat()]

  const shortMath = ['mrow', ['msub', ['mi', 'x'], ['mi', 'i']], ['mo', '+'], ['mn', '1']]
  const makeBlocks = () => [
    {
      k: 'table',
      sides: Array(10).fill(''),
      rows: [
        Array.from({ length: 10 }, (_, i) => [{ t: `Column_${i}_Header_Long` }]),
        Array.from({ length: 10 }, (_, i) => [{ t: `Value_${i}_1234567890` }]),
      ],
    },
    { k: 'math', m: wideMath, says: 'long display sum' },
    { k: 'p', s: [{ t: 'Short ' }, { t: 'x_i + 1', m: shortMath }, { t: ' and wide ' }, { t: 'sum', m: wideMath }, { t: ' and path ' }, { t: longPath, y: 'c' }, { t: ' and link ' }, { t: longUrl, a: longUrl }] },
    {
      k: 'chart',
      s: [{ t: 'Heatmap ' + longPath }],
      chart: {
        form: 'cells',
        x: 'Col',
        y: 'Row',
        series: Array.from({ length: 14 }, (_, i) => `Metric_${i}_Long`),
        labels: ['alpha_service_long', 'beta_service_long'],
        values: Array.from({ length: 14 }, (_, i) => [i * 10, i * 20 + 5]),
      },
    },
    {
      k: 'chart',
      s: [{ t: 'Line chart' }],
      chart: { form: 'lines', x: 'Time', y: 'Latency', low: 0, high: 100, up: [0, 50, 100], labels: ['t0', 't1', 't2'], values: [[10, 60, 90]] },
    },
    {
      k: 'chart',
      s: [{ t: 'Bar chart' }],
      chart: { form: 'bars', x: 'Service', y: 'Count', low: 0, high: 100, up: [0, 50, 100], labels: ['alpha_service_very_long_name', 'beta_service_very_long_name'], values: [[40, 85]] },
    },
    {
      k: 'chart',
      s: [{ t: 'Plane chart' }],
      picture: widePng,
      chart: { form: 'plane', x: 'x', y: 'y', low: 0, high: 1, ends: [0, 1], across: [0, 0.5, 1], up: [0, 0.5, 1] },
    },
    {
      k: 'drawing',
      says: 'Wide architecture diagram',
      drawing: { w: 160, h: 6, lines: [[0, 2, 318, 2]], arrows: [[158, 1, 1]], texts: [{ x: 2, y: 0, t: 'A'.repeat(140) }] },
    },
    {
      k: 'code',
      lang: 'go',
      says: longPath,
      lines: [[{ t: 'func VerifyVeryLongUnbrokenSignature(' + 'param string, '.repeat(12) + ') error { return nil }' }]],
    },
    {
      k: 'diff',
      says: longPath,
      diff: [{ k: 'a', n: 1200, t: '    return verifyVeryLongUnbrokenDiffLine(' + 'arg, '.repeat(30) + ')' }],
    },
    { k: 'picture', picture: widePng, says: 'Wide 1200px picture ' + longPath },
    {
      k: 'table',
      sides: ['', ''],
      rows: [
        [[{ t: 'Case' }], [{ t: 'Formula' }]],
        [[{ t: 'Short' }], [{ t: 'inline ' }, { t: 'x_i + 1', m: shortMath }, { t: ' here' }]],
        [[{ t: 'Wide' }], [{ t: 'sum', m: wideMath }]],
      ],
    },
  ]

  await open('a')
  const it = document.createElement('div')
  it.className = 'it'
  const wrap = document.createElement('div')
  wrap.className = 'said-all answer'
  wrap.append(it)

  const appendAll = parent => { for (const b of makeBlocks()) parent.append(block(b)) }
  appendAll(it)
  const quote = document.createElement('blockquote')
  appendAll(quote)
  it.append(quote)
  const ul = document.createElement('ul')
  const li = document.createElement('li')
  appendAll(li)
  ul.append(li)
  it.append(ul)
  $('#talk').append(wrap)

  const html = document.documentElement, body = document.body, app = $('#app')
  const prev = {
    hw: html.style.width, bw: body.style.width, br: body.style.right,
    aw: app.style.width, ar: app.style.right,
  }
  try {
    // Wait for 1200px data-URI PNGs to decode so their natural width is active in layout
    await Promise.all([...wrap.querySelectorAll('img')].map(img => img.complete ? Promise.resolve() : new Promise(r => { img.onload = img.onerror = r })))

    const failures = []
    for (const w of [360, 390, 428]) {
      html.style.width = w + 'px'
      body.style.width = w + 'px'
      body.style.right = 'auto'
      app.style.width = w + 'px'
      app.style.right = 'auto'
      await sleep(40)
      for (const [name, node] of [['document', html], ['body', body], ['list', $('#list')], ['home-scroll', $('#home-scroll')], ['chat', $('#chat')], ['scroll', $('#scroll')], ['team', $('#team')]]) {
        if (node.scrollWidth > node.clientWidth) failures.push(`${w}px ${name}: sw=${node.scrollWidth} cw=${node.clientWidth}`)
      }
      const d = sheet('Overflow check ' + longPath, block(makeBlocks()[0]), block(makeBlocks()[6]), block(makeBlocks()[7]), document.createTextNode(longUrl))
      await sleep(30)
      const sb = $('#sheet-body')
      if (sb.scrollWidth > sb.clientWidth) failures.push(`${w}px sheet-body: sw=${sb.scrollWidth} cw=${sb.clientWidth}`)
      d.close()
    }
    check('no wide top-level, quoted, listed, or sheet block causes sideways overflow at 360, 390, or 428px',
      failures.length === 0, failures.join('; '))

    const wideSpans = [...wrap.querySelectorAll('.math-inline')].filter(s => s.querySelector('math')?.getAttribute('aria-label') === 'sum')
    const shortSpans = [...wrap.querySelectorAll('.math-inline')].filter(s => s.querySelector('math')?.getAttribute('aria-label') === 'x_i + 1')
    const wideOk = wideSpans.length >= 6 && wideSpans.every(s => s.classList.contains('is-wide') && s.tabIndex === 0 && s.scrollWidth > s.clientWidth && s.classList.contains('goes-right'))
    const shortOk = shortSpans.length >= 6 && shortSpans.every(s => !s.classList.contains('is-wide') && !s.hasAttribute('tabindex') && getComputedStyle(s).display === 'inline')
    check('wide inline math gets its own horizontal scroller in paragraphs, lists, quotes, and tables while short formulas stay inline',
      wideOk && shortOk,
      JSON.stringify({
        wide: wideSpans.map(s => ({ cls: s.className, cw: s.clientWidth, sw: s.scrollWidth, tab: s.tabIndex })),
        short: shortSpans.map(s => ({ cls: s.className, display: getComputedStyle(s).display, tab: s.hasAttribute('tabindex') })),
      }))

    const wideDraw = wrap.querySelector('.drawing')?.parentElement
    const wideCells = wrap.querySelector('.cells')?.parentElement
    check('wide drawing and heatmap cells get horizontal scroll fades and keyboard tabindex',
      wideDraw?.tabIndex === 0 && wideDraw.classList.contains('goes-right') &&
        wideCells?.tabIndex === 0 && wideCells.classList.contains('goes-right'),
      JSON.stringify({
        draw: wideDraw && { tab: wideDraw.tabIndex, cls: wideDraw.className, cw: wideDraw.clientWidth, sw: wideDraw.scrollWidth },
        cells: wideCells && { tab: wideCells.tabIndex, cls: wideCells.className, cw: wideCells.clientWidth, sw: wideCells.scrollWidth },
      }))

    const scrollerOverflowX = ['#scroll', '#home-scroll', '#sheet-body', '#list', '#chat', '#team', '#app'].map(sel => [sel, getComputedStyle($(sel)).overflowX])
    const hiddenBars = ['.wide-one', '.table-wrap', '.code-pre', '.diff-slab', '.math-inline.is-wide'].every(sel => {
      const n = wrap.querySelector(sel)
      return n && getComputedStyle(n).scrollbarWidth === 'none'
    })
    check('main scrollers and panes clip horizontal overflow and inner horizontal scrollers hide system scrollbars',
      scrollerOverflowX.every(([, ox]) => ox === 'clip' || ox === 'hidden') && hiddenBars,
      JSON.stringify({ scrollerOverflowX, hiddenBars }))
  } finally {
    html.style.width = prev.hw
    body.style.width = prev.bw
    body.style.right = prev.br
    app.style.width = prev.aw
    app.style.right = prev.ar
    wrap.remove()
  }
}

// foldedHomeDiff verifies a folded single-file diff on mobile Home Focus Stage keeps buttons above
// the fold, uses no negative text-indent, and does not duplicate +add/-del in the file separator.
async function foldedHomeDiff() {
  const { question } = await import('/ask.js')
  const host = document.createElement('div')
  host.style.cssText = 'position:fixed;inset:0 auto auto 0;width:390px;height:844px;overflow-y:auto;padding:64px 18px 24px;z-index:9999;background:var(--bg)'
  document.body.append(host)
  try {
    const q = {
      id: 'q-home-fold', kind: 'edit', digest: 'd-hf', asks: 'Make this edit to auth.go?', whole: true,
      notes: ['Rule: Ask first mode asks before editing files.'],
      body: [{
        k: 'diff', says: 'internal/web/middleware/auth.go',
        diff: Array.from({ length: 40 }, (_, i) => ({
          k: i % 3 === 0 ? 'a' : '',
          n: i + 1,
          t: `    // Line ${i + 1}: keep middleware ordering strict for proxy forwarded headers across routes`,
        })),
      }],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
    }
    const view = question('a', q, () => {}, { home: true, title: 'Refactor auth', queueTotal: 1 })
    host.append(view)
    await sleep(40)
    const lineCount = view.querySelectorAll('.diff-line').length
    const sepStats = view.querySelectorAll('.diff-file-sep .diff-stat').length
    const indent = getComputedStyle(view.querySelector('.diff-code')).textIndent
    const pairBottom = Math.round(view.querySelector('.action-pair').getBoundingClientRect().bottom)
    check('folded Home diff shows at most 6 lines, drops duplicate stats and negative indent, and keeps actions within 844px',
      lineCount <= 6 && sepStats === 0 && indent === '0px' && pairBottom <= 844,
      JSON.stringify({ lineCount, sepStats, indent, pairBottom }))
  } finally {
    host.remove()
  }
}

// pastAnswerPresentation verifies short past answers hide Read in full and show Copy answer,
// past answers do not inherit a later model name, and code/table blocks are not line-clamped as -webkit-box.
async function pastAnswerPresentation() {
  const now = Date.now()
  await test('rows', [
    { id: 'a', title: 'First', state: 'done', place: 'x', now: '', model: 'anthropic/claude-opus-4-6', when: now },
    { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
  ])
  await open('a')
  await test('holds', [
    me('short?'),
    { kind: 'text', text: 'Yes, done.' },
    me('code?'),
    { kind: 'text', text: '```go\nfunc a() {}\nfunc b() {}\nfunc c() {}\nfunc d() {}\nfunc e() {}\nfunc f() {}\n```' },
    me('now?'),
    { kind: 'text', text: 'Current reply.' },
  ])
  await wait('three answers rendered', () => document.querySelectorAll('#talk .said-all').length === 3)
  const [shortPast, codePast, present] = [...document.querySelectorAll('#talk .said-all')]
  const shortReadFull = shortPast.querySelector('.past-toggle')
  const shortCopy = shortPast.querySelector('.answer-foot .copy')
  const shortModel = shortPast.querySelector('.answer-foot-model')
  check('short past answer hides Read in full and exposes Copy answer',
    shortReadFull.hidden && shortCopy.offsetHeight > 0,
    JSON.stringify({ readFullHidden: shortReadFull.hidden, copyH: shortCopy.offsetHeight }))
  check('past answer without per-entry model does not display the current session model',
    shortModel.textContent === '' && present.querySelector('.answer-foot-model').textContent === 'claude-opus-4-6',
    JSON.stringify({ pastModel: shortModel.textContent, presentModel: present.querySelector('.answer-foot-model').textContent }))
  const firstCodeBlock = codePast.querySelector('.it > :first-child')
  check('clamped code-first past answer keeps Read in full without display:-webkit-box',
    !codePast.querySelector('.past-toggle').hidden && getComputedStyle(firstCodeBlock).display !== '-webkit-box',
    JSON.stringify({ readFullHidden: codePast.querySelector('.past-toggle').hidden, display: getComputedStyle(firstCodeBlock).display }))
  await test('holds', [])
  await test('rows', [
    { id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: now },
    { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
  ])
}

// minimalDomMutations verifies streaming chat chunks and session list updates only mutate nodes
// that actually changed instead of rebuilding triggers, #earlier, past answers, and untouched rows.
async function minimalDomMutations() {
  const now = Date.now()
  await open('a')
  const base = Array.from({ length: 25 }, (_, i) => [me('m' + i), { kind: 'text', text: 'Answer ' + i }]).flat()
  await test('holds', [...base, me('stream'), { kind: 'text', text: 'start' }])
  await wait('earlier button and stream message', () => $('#earlier') && $('#talk').innerText.includes('start'))
  await sleep(100)

  let triggerMuts = 0, earlierRemoved = 0, totalChatMuts = 0
  const chatObs = new MutationObserver(records => {
    for (const r of records) {
      totalChatMuts++
      if (r.target === $('#btn-mode') || r.target === $('#btn-model')) triggerMuts++
      for (const n of r.removedNodes) if (n.id === 'earlier') earlierRemoved++
    }
  })
  chatObs.observe($('#chat'), { childList: true, attributes: true, subtree: true })
  for (let c = 1; c <= 5; c++) {
    const chunkText = 'start' + ' word'.repeat(c)
    await test('holds', [...base, me('stream'), { kind: 'text', text: chunkText }])
    await wait('chunk ' + c, () => $('#talk').innerText.includes(chunkText))
  }
  chatObs.disconnect()
  check('streaming chunks do not rebuild triggers, #earlier, or untouched past answers',
    triggerMuts === 0 && earlierRemoved === 0 && totalChatMuts < 40,
    JSON.stringify({ triggerMuts, earlierRemoved, totalChatMuts }))

  // List update on 20 sessions
  const twenty = Array.from({ length: 20 }, (_, i) => ({
    id: 's' + i, title: 'Session ' + i, state: i === 0 ? 'works' : 'done',
    now: i === 0 ? 'Step 1' : '', place: 'repo', when: now - i * 60e3,
  }))
  await test('rows', twenty)
  await wait('20 sessions rendered', () => document.querySelectorAll('#rows a.row').length === 20)
  let attrMuts = 0, childMuts = 0
  const listObs = new MutationObserver(records => {
    for (const r of records) {
      if (r.type === 'attributes') attrMuts++
      if (r.type === 'childList' && r.target === $('#rows')) childMuts++
    }
  })
  listObs.observe($('#rows'), { childList: true, attributes: true, subtree: true })
  await test('rows', twenty.map((r, i) => i === 0 ? { ...r, now: 'Step 2' } : r))
  await wait('row 0 text updated', () => $('#rows').innerText.includes('Step 2'))
  check('updating one session text causes zero attribute/childList churn on untouched rows',
    attrMuts === 0 && childMuts === 0,
    JSON.stringify({ attrMuts, childMuts }))

  childMuts = 0
  await test('rows', twenty.map((r, i) => i === 15 ? { ...r, state: 'works', now: 'Started' } : r))
  await wait('row 15 moved to active', () => $('#rows').innerText.includes('Started'))
  listObs.disconnect()
  check('reordering one session moves only that row instead of replacing all 20 rows',
    childMuts <= 4,
    `childMuts=${childMuts}`)

  await test('holds', [])
  await test('rows', [
    { id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: now },
    { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
  ])
}

// calmListMetadata verifies the calm Sessions list keeps folder/branch, timestamp, machine name,
// team-lead questions, and Earlier grouping for long lists.
async function calmListMetadata() {
  const now = Date.now()
  const rows = [
    { id: 'a', title: 'Top ask', state: 'asks', asksId: 'q-top', now: 'Run make?', place: 'repo-a · main', when: now },
    { id: 'b', title: 'Working task', state: 'works', now: 'Running tests', place: 'repo-b · feat/x', when: now - 5 * 60e3 },
    { id: 'c', title: 'Lead session', state: 'asks', asksId: 'q-lead', now: 'Edit c.go?', place: 'repo-c · fix', byTeam: false, team: { kind: 'Swarm', goal: 'Ship C', done: 1, all: 2, working: 1 }, when: now - 10 * 60e3 },
    { id: 'd', title: 'Finished goal', state: 'done', now: 'goal reached', place: 'repo-d · main', when: now - 2 * 864e5 },
  ]
  await test('rows', rows)
  const findRow = title => [...document.querySelectorAll('#rows a.row')].find(r => r.querySelector('.session-row-title')?.textContent === title)
  const workRow = await wait('working row in list', () => findRow('Working task'))
  const doneRow = findRow('Finished goal')
  const leadRow = findRow('Lead session')
  const teamEl = findRow('Ship C')
  check('Home header shows the connected machine name even when Focus Stage is active',
    !!$('#machine')?.textContent.trim(),
    JSON.stringify($('#machine')?.textContent))
  check('working session row shows folder/branch and timestamp',
    workRow.innerText.includes('repo-b · feat/x') && workRow.innerText.includes('5m'),
    workRow.innerText)
  check('done session row with a summary still shows folder/branch and date',
    doneRow.innerText.includes('goal reached') && doneRow.innerText.includes('repo-d · main') && !!doneRow.querySelector('.session-row-when')?.textContent.trim(),
    doneRow.innerText)
  check('a session with a team and its own question shows both the team row and its question row',
    !!teamEl && !!leadRow && leadRow.dataset.state === 'asks' && leadRow.innerText.includes('Edit c.go?'),
    JSON.stringify({ hasTeam: !!teamEl, hasLead: !!leadRow, leadState: leadRow?.dataset.state, leadText: leadRow?.innerText }))

  // Long list (>10 sessions) shows Earlier grouping
  const longRows = Array.from({ length: 12 }, (_, i) => ({
    id: 's' + i, title: 'Session ' + i, state: 'done', now: '', place: 'repo-' + i,
    when: i < 6 ? now - i * 60e3 : now - (i - 4) * 864e5,
  }))
  await test('rows', longRows)
  await wait('12th session in long list', () => findRow('Session 11'))
  check('a long session list groups older done sessions under Earlier',
    [...document.querySelectorAll('#rows .part')].some(h => h.textContent === 'Earlier'))

  await test('rows', [
    { id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: now },
    { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now },
  ])
  await wait('restored default rows after calmListMetadata', () => findRow('First'))
}

// homeConcurrentAnswer verifies Home Focus Stage rescues Decline drafts and announces when
// another device answers, and confirms lost-in-flight answers via byThisPage without false alerts.
async function homeConcurrentAnswer() {
  const now = Date.now()
  localStorage.removeItem('draft:a')
  localStorage.removeItem('words:a')
  // 1. Another device answers while Decline sheet is open on Home
  await open('a')
  const { id: q1 } = await test('asks')
  await wait('q1 in chat', () => $('#chat-ask'))
  await test('rows', [
    { id: 'a', title: 'First', state: 'asks', asksId: q1, now: 'Run it?', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  $('#back').click()
  await wait('q1 on home focus stage', () => $('#focus-stage .decision-card') && !$('#focus-stage .stage-deck.early'))
  await click('Decline…')
  await wait('decline sheet open on home', () => $('#sheet').open && $('#sheet textarea'))
  type('keep my home decline note', $('#sheet textarea'))
  $('#tip')?.replaceChildren()
  await test('answered')
  await test('rows', [
    { id: 'a', title: 'First', state: 'works', now: 'Working', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  await wait('sheet closes when another device answers', () => !$('#sheet').open && $('#focus-stage .calm-stage'))
  await sleep(150)
  check('Home announces when another device answers and moves the Decline draft to draft:<id>',
    $('#tip').innerText.includes('answered elsewhere') && !localStorage.getItem('words:a') && (localStorage.getItem('draft:a') || '').includes('keep my home decline note'),
    JSON.stringify({ tip: $('#tip').innerText, words: localStorage.getItem('words:a'), draft: localStorage.getItem('draft:a') }))
  localStorage.removeItem('draft:a')
  $('#tip')?.replaceChildren()

  // 2. Answer response lost in flight on Home, then list shows session working: byThisPage confirms it was ours
  const { id: q2 } = await test('asks')
  await test('rows', [
    { id: 'a', title: 'First', state: 'asks', asksId: q2, now: 'Run it?', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  await wait('q2 on home focus stage', () => $('#focus-stage .decision-card') && !$('#focus-stage .stage-deck.early'))
  await click('Decline…')
  await wait('decline sheet for lost answer', () => $('#sheet').open && $('#sheet textarea'))
  type('lost home decline', $('#sheet textarea'))
  await sleep(800)
  await test('lose')
  await click('Send decline')
  await wait('lost error on home decline sheet', () => $('#sheet .err')?.textContent)
  await test('answer')
  await test('answered')
  $('#tip')?.replaceChildren()
  await test('rows', [
    { id: 'a', title: 'First', state: 'works', now: 'Working', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  await wait('calm stage after lost home answer settles', () => !$('#sheet').open && $('#focus-stage .calm-stage'))
  await sleep(300)
  check('Home confirms a lost-in-flight answer via byThisPage without claiming answered elsewhere',
    !$('#tip').innerText.includes('answered elsewhere') && !localStorage.getItem('words:a') && !localStorage.getItem('draft:a'),
    JSON.stringify({ tip: $('#tip').innerText, words: localStorage.getItem('words:a'), draft: localStorage.getItem('draft:a') }))
}

// tableGap verifies a right-aligned column followed by a left-aligned column keeps a visible gap.
async function tableGap() {
  const { block } = await import('/blocks.js')
  const host = document.createElement('div')
  host.style.width = '390px'
  document.body.append(host)
  try {
    const wrap = block({
      k: 'table',
      sides: ['', 'right', ''],
      rows: [
        [[{ t: 'Service' }], [{ t: 'RAM MB' }], [{ t: 'Status' }]],
        [[{ t: 'billing-core' }], [{ t: '4,890' }], [{ t: 'Warning' }]],
      ],
    })
    host.append(wrap)
    const cells = wrap.querySelectorAll('tbody tr td')
    const rightRange = document.createRange(), leftRange = document.createRange()
    rightRange.selectNodeContents(cells[1])
    leftRange.selectNodeContents(cells[2])
    const gap = Math.round(leftRange.getBoundingClientRect().left - rightRange.getBoundingClientRect().right)
    check('a right-aligned table column leaves spacing before a following left-aligned column', gap >= 12, `gap=${gap}px`)
  } finally {
    host.remove()
  }
}

// diffLayout verifies chat diff notes are never covered by action buttons, approval diffs wrap
// cleanly with full-width row fills, non-approval diffs span full horizontal scroll width, and
// 4-digit line numbers fit without overflow.
async function diffLayout() {
  const { question } = await import('/ask.js')
  const { diff } = await import('/blocks.js')
  const scroller = document.createElement('div')
  scroller.style.cssText = 'position:fixed;inset:0 auto auto 0;width:390px;height:600px;overflow-y:auto;padding:0 20px;z-index:9999;background:var(--bg)'
  document.body.append(scroller)
  try {
    const diffLines = Array.from({ length: 40 }, (_, i) => ({
      k: i % 2 === 0 ? 'a' : 'd',
      n: 1200 + i,
      t: `    if err := verifySessionProof(ctx, req, tokenHash_${1200 + i}, extraLongContextParameterThatForcesHorizontalScrolling_${i}); err != nil { return err }`,
    }))
    const q = {
      id: 'q-diff-layout', kind: 'edit', digest: 'd-dl', asks: 'Make this edit to auth.go?', whole: true,
      notes: [
        'Rule: Ask first mode asks before editing files.',
        'Second model: Changes authentication checks across many lines and asked for your review.',
        'Working model: Keeps middleware ordering deterministic during session verification.',
      ],
      body: [{ k: 'diff', says: 'internal/auth/middleware.go', diff: diffLines }],
      options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'Yes, allow all edits this session', yes: true }, { n: 2, label: 'No', note: true }],
    }
    const view = question('a', q, () => {}, { home: false })
    scroller.append(view)
    view.querySelector('.reveal-btn').click()
    await sleep(60)
    const slab = view.querySelector('.diff-slab')
    const notes = [...view.querySelectorAll('.policy-note, .model-note')]
    const lastNote = notes.at(-1)
    const actions = view.querySelector('.chat-ask-actions')
    const nr = lastNote.getBoundingClientRect(), ar = actions.getBoundingClientRect()
    check('chat approval actions never cover the notes above them',
      ar.top >= nr.bottom - 1,
      `noteBottom=${Math.round(nr.bottom)} actionsTop=${Math.round(ar.top)}`)

    const addLine = view.querySelector('.diff-line.is-add')
    check('approval diff wraps long lines inside the viewport so nothing hides off-screen',
      slab.scrollWidth <= slab.clientWidth && addLine.getBoundingClientRect().height > 30,
      `scrollW=${slab.scrollWidth} clientW=${slab.clientWidth} lineH=${Math.round(addLine.getBoundingClientRect().height)}`)

    const ln = view.querySelector('.diff-ln')
    check('4-digit diff line numbers fit their column without overflowing',
      ln.scrollWidth <= ln.clientWidth,
      `lnScrollW=${ln.scrollWidth} lnClientW=${ln.clientWidth}`)

    const readDiff = diff(diffLines)
    scroller.append(readDiff)
    readDiff.scrollLeft = 400
    const readAdd = readDiff.querySelector('.diff-line.is-add')
    const readLineW = Math.round(readAdd.getBoundingClientRect().width)
    check('added diff line background covers the full horizontal scroll width outside approvals',
      readDiff.scrollWidth > readDiff.clientWidth + 100 && readLineW >= readDiff.scrollWidth - 2,
      `lineW=${readLineW} scrollW=${readDiff.scrollWidth} clientW=${readDiff.clientWidth}`)
  } finally {
    scroller.remove()
  }
}

// largeTextLayout verifies the root stylesheet does not hardcode 16px on html/body and that the
// code-band Copy button never breaks mid-word at large text sizes.
async function largeTextLayout() {
  const htmlFontRule = [...document.styleSheets].flatMap(s => {
    try { return [...s.cssRules] } catch { return [] }
  }).find(r => r.selectorText && /\bhtml\b/.test(r.selectorText) && r.style?.fontSize === '16px')
  check('root stylesheet does not lock html font-size to 16px', !htmlFontRule, htmlFontRule?.cssText || '')

  const { codeBand } = await import('/blocks.js')
  const host = document.createElement('div')
  host.style.width = '360px'
  host.style.padding = '0 20px'
  document.body.append(host)
  const prevSize = document.documentElement.style.fontSize
  try {
    document.documentElement.style.fontSize = '24px'
    const band = codeBand({ k: 'code', says: 'internal/worker/batch_dispatcher_long_filename.go', lines: [[{ t: 'func Flush() {}' }]] })
    host.append(band)
    const btn = band.querySelector('.copy-btn')
    const label = btn.querySelector('span')
    const range = document.createRange()
    range.selectNodeContents(label)
    const lineCount = range.getClientRects().length
    check('code band Copy button stays on one line at large text sizes',
      lineCount === 1 && getComputedStyle(btn).whiteSpace === 'nowrap',
      `lines=${lineCount} ws=${getComputedStyle(btn).whiteSpace} w=${Math.round(btn.getBoundingClientRect().width)}`)
  } finally {
    document.documentElement.style.fontSize = prevSize
    host.remove()
  }
}

// questionWhileScrolledUp verifies a question arriving while reading earlier chat history shows a
// visible jump button that scrolls directly to the question.
async function questionWhileScrolledUp() {
  await open('a')
  const many = Array.from({ length: 30 }, (_, i) => [me('earlier ' + i), { kind: 'text', text: 'Reply ' + i + ' with enough text to fill the viewport comfortably.' }]).flat()
  await test('holds', many)
  await wait('last message for scroll test', () => $('#talk').innerText.includes('Reply 29'))
  const scroller = $('#scroll')
  scroller.scrollTop = 0
  scroller.dispatchEvent(new Event('scroll'))
  await sleep(50)
  await test('asks')
  await wait('question inserted below viewport', () => $('#chat-ask'))
  await sleep(50)
  const sr = scroller.getBoundingClientRect()
  const ar = $('#chat-ask').getBoundingClientRect()
  const jumpBtn = $('#new')
  check('a question arriving while scrolled up keeps a visible jump button',
    ar.top >= sr.bottom - 48 && !$('#dock').hidden && !!jumpBtn && !jumpBtn.hidden && jumpBtn.offsetHeight > 0,
    JSON.stringify({ askTop: Math.round(ar.top), scrollerBottom: Math.round(sr.bottom), dockHidden: $('#dock').hidden, hasNew: !!jumpBtn, newHidden: jumpBtn?.hidden }))
  if (jumpBtn && !jumpBtn.hidden) {
    jumpBtn.click()
    await wait('question scrolled into view after clicking jump', () => {
      const r = $('#chat-ask')?.getBoundingClientRect()
      return r && r.top < scroller.getBoundingClientRect().bottom - 48
    })
    await wait('jump button hides once question is in view', () => $('#new')?.hidden)
    check('clicking the jump button brings the question into view and hides the button', $('#new').hidden)
  }
  await test('answered')
  await wait('composer back after questionWhileScrolledUp', () => $('#text'))
  await test('holds', [])
}

// sheetSettle verifies agree() and sure() reject activation during the 700ms settle window,
// sure() prevents double invocation while busy, and .early timers never bleed across sheets.
async function sheetSettle() {
  const { agree, sheet, sure } = await import('/ui.js')

  // 1. agree() must ignore activation within 700ms settle (e.g. keyboard Enter/Space)
  let resolved = null
  const p = agree({ title: 'Trust folder', asks: 'Trust this project?', notes: [] }).then(v => { resolved = v })
  await sleep(50)
  button('Yes').click()
  await sleep(50)
  check('agree ignores Yes activation during the 700ms settle window', resolved === null && $('#sheet').open, `resolved=${resolved} open=${$('#sheet').open}`)
  await sleep(700)
  button('Yes').click()
  await p
  check('agree accepts Yes once settle has elapsed', resolved === true && !$('#sheet').open, `resolved=${resolved}`)

  // 2. sure() must ignore activation during settle and ignore double clicks while busy
  let sureCalls = 0
  sure('Delete item', 'Are you sure?', 'Delete now', async () => {
    sureCalls++
    await sleep(120)
  })
  await sleep(50)
  button('Delete now').click()
  await sleep(50)
  check('sure ignores activation during the 700ms settle window', sureCalls === 0 && $('#sheet').open, `calls=${sureCalls}`)
  await sleep(700)
  button('Delete now').click()
  button('Delete now').click()
  await wait('sure closes after async action', () => !$('#sheet').open)
  check('sure runs its action once even on rapid double click', sureCalls === 1, `calls=${sureCalls}`)

  // 3. Closing an early sheet and opening a plain sheet must not leave .early on #sheet-body
  sure('First', 'Sub', 'Go', () => {})
  await sleep(80)
  $('#sheet').close()
  sheet('Plain sheet', document.createElement('p'))
  check('opening a normal sheet clears .early left by an earlier confirm sheet', !$('#sheet-body').classList.contains('early'))
  $('#sheet').close()

  // 4. An old settle timer from a closed sheet must not prematurely clear .early on a new agree()
  sure('Old', 'Sub', 'Go', () => {})
  await sleep(550)
  $('#sheet').close()
  const p2 = agree({ title: 'New trust', asks: 'Trust?', notes: [] })
  await sleep(250) // 800ms after first sheet (>700ms), only 250ms into second sheet (<700ms)
  check('a previous sheet settle timer does not clear .early on a newer confirm sheet', $('#sheet-body').classList.contains('early'))
  $('#sheet').close()
  await p2
}

// staleQuestionCache verifies missing asksId never reuses an earlier cached question on Home Focus
// Stage, and leaving asks state prunes qCache.
async function staleQuestionCache() {
  const now = Date.now()
  await open('a')
  const { id: q1 } = await test('asks?text=bigedit')
  await wait('q1 synced in chat', () => $('#chat-ask'))
  await test('rows', [
    { id: 'a', title: 'First', state: 'asks', asksId: q1, now: 'Edit big.go?', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  $('#back').click()
  await wait('q1 shown on home', () => $('#focus-stage').innerText.includes('Make this edit to big.go?'))
  // Server sends a new question row WITHOUT asksId (older session): Home must NOT stay stuck on q1.
  await test('rows', [
    { id: 'a', title: 'First', state: 'asks', now: 'Run rm -rf /tmp/x?', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  await sleep(1000)
  const text = $('#focus-stage').innerText
  check('a row without asksId never stays stuck on a stale cached question',
    text.includes('Run rm -rf /tmp/x?') && !text.includes('Make this edit to big.go?'),
    text)
  await test('answered')
  await test('rows', [
    { id: 'a', title: 'First', state: 'works', now: '', place: 'notes', when: now },
    { id: 'b', title: 'Second', state: 'done', now: '', place: 'notes', when: now },
  ])
  await wait('calm stage after staleQuestionCache', () => $('#focus-stage .calm-stage'))
}

// focusStage verifies answering directly from Home Focus Stage, 700ms settle lock, and Whole fold/reveal lock.
async function focusStage() {
  const { question } = await import('/ask.js')
  const host = document.createElement('div')
  document.body.append(host)
  const bigEdit = {
    id: 'q-fold', digest: 'd1', asks: 'Edit 2 files?', whole: true,
    body: [
      { k: 'diff', says: 'a.go', diff: Array.from({ length: 12 }, (_, i) => ({ k: 'a', n: i + 1, t: 'line ' + i })) },
      { k: 'diff', says: 'b.go', diff: [{ k: 'a', n: 1, t: 'other file' }] },
    ],
    options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
  }
  const view = question('a', bigEdit, () => {}, { home: false })
  host.append(view)
  const allowBtn = [...view.querySelectorAll('button')].find(b => b.textContent === 'Allow edit')
  check('a folded multi-file edit locks the allow button', allowBtn.disabled && view.classList.contains('early') && !!view.querySelector('.reveal-btn'))
  view.querySelector('.reveal-btn').click()
  await sleep(750)
  const slab = view.querySelector('.diff-slab')
  slab.scrollTop = slab.scrollHeight
  slab.dispatchEvent(new Event('scroll'))
  await sleep(50)
  check('after revealing all files and scrolling to bottom, allow unlocks', !allowBtn.disabled && view.innerText.includes('b.go') && !view.classList.contains('early'))
  host.remove()

  // Countdown over 60s counts by the second (e.g. "in 4m 12s") and single-file diff rail summary shows line numbers.
  const { until } = await import('/ui.js')
  const { railSummary } = await import('/ask.js')
  const countStr = until(Date.now() + 252 * 1000)
  check('question countdown counts by the second above one minute', /^in 4m 1[12]s$/.test(countStr), countStr)
  const oneFileEdit = {
    id: 'q-range', digest: 'd2', asks: 'Edit cart.py?',
    body: [{ k: 'diff', says: 'cart.py', diff: [{ k: '', n: 12, t: 'def add():' }, { k: 'a', n: 15, t: 'if count < 1:' }, { k: '', n: 17, t: 'return' }] }],
    options: [{ n: 0, label: 'Yes', yes: true }, { n: 1, label: 'No', note: true }],
  }
  const gotSummary = railSummary(oneFileEdit)
  const gotText = [...gotSummary.children].map(c => c.textContent).join(' ')
  check('wide rail card shows exact line range for single-file diff', gotText === 'cart.py · lines 12\u201317 · 1 file', gotText)

  // Live activity line shows what runs now with the small axolotl.
  await open('a')
  await test('status?text=' + encodeURIComponent('Running tests'))
  await wait('live activity line with summary and axolotl', () => $('#tail .live-line .axo-inline') && $('#tail .live-line').innerText.includes('Running tests'))
  check('live activity line renders what runs now with the small axolotl', $('#tail .live-line .axo-inline') && $('#tail .live-line').innerText.includes('Running tests'), $('#tail').innerText)
  await test('status?text=done')

  // Live Home Focus Stage with session a asking
  await open('a')
  const { id: qid } = await test('asks')
  await wait('the live question in chat', () => $('#chat-ask'))
  const now = Date.now()
  await test('rows', [{ id: 'a', title: 'First', state: 'asks', asksId: qid, now: 'Run it?', place: 'notes', when: now }, { id: 'b', title: 'Second', state: 'done', place: 'notes', when: now }])
  $('#back').click()
  await wait('the focus stage card on home', () => $('#focus-stage .decision-card') && $('#focus-stage').innerText.includes('Run it?'))
  check('home focus stage starts with settle lock or wide review card', !!$('#focus-stage .decision-card'))
  await sleep(800)
  const homeApprove = [...$('#focus-stage').querySelectorAll('button')].find(b => b.textContent === 'Run command')
  if (homeApprove) {
    homeApprove.click()
    await wait('home approval sent', async () => (await test('sent')).some(s => /^a answers 0 /.test(s)))
  }
  await test('answered')
  await test('rows', [{ id: 'a', title: 'First', state: 'works', place: 'notes', now: '', when: now }, { id: 'b', title: 'Second', state: 'done', place: 'notes', when: now }])
  await wait('calm stage once nothing waits', () => $('#focus-stage .calm-stage'))
  check('calm stage shows when nothing waits', $('#focus-stage').innerText.includes('Nothing waits for you'))
}

// themeAndChoosers verifies theme switcher and Mode chooser focus/draft preservation.
async function themeAndChoosers() {
  $('#devices').click()
  await wait('devices & appearance sheet', () => $('#sheet').open && button('Dark'))
  button('Dark').click()
  check('dark theme applies obsidian background', document.documentElement.dataset.theme === 'dark' && getComputedStyle(document.body).backgroundColor === 'rgb(16, 17, 16)', getComputedStyle(document.body).backgroundColor)
  button('Light').click()
  check('light theme applies linen background', document.documentElement.dataset.theme === 'light' && getComputedStyle(document.body).backgroundColor === 'rgb(246, 245, 240)', getComputedStyle(document.body).backgroundColor)
  button('System').click()
  check('system theme clears explicit override', !document.documentElement.hasAttribute('data-theme'))
  $('#sheet').close()

  await open('a')
  type('keep this text')
  $('#text').focus()
  $('#text').dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', shiftKey: true, bubbles: true }))
  await wait('mode chooser opens on Shift+Tab', () => $('#sheet').open || $('#pop-mode').matches(':popover-open'))
  if ($('#sheet').open) $('#sheet').close()
  else $('#pop-mode').hidePopover()
  await sleep(100)
  check('closing mode chooser preserves draft text', $('#text').value === 'keep this text', $('#text').value)
  type('')
}

// badHash verifies malformed percent-encoding in the hash never breaks the page, and IDs are encoded.
async function badHash() {
  location.hash = '#chat/%zz'
  await sleep(150)
  check('a malformed chat hash falls back to list without error', $('#app').dataset.view === 'list', $('#app').dataset.view)
  location.hash = '#team/%E0%A4%A'
  await sleep(150)
  check('a malformed team hash falls back to list without error', $('#app').dataset.view === 'list', $('#app').dataset.view)
  location.hash = '#recap/%zz'
  await sleep(150)
  check('a malformed recap hash falls back to list without error', $('#app').dataset.view === 'list', $('#app').dataset.view)
  const now = Date.now()
  await test('rows', [{ id: 'a/b%c', title: 'Special', state: 'done', place: 'x', now: '', when: now }, { id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: now }, { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now }])
  const special = await wait('row with special id', () => [...document.querySelectorAll('#rows .row')].find(r => r.innerText.includes('Special')))
  check('a row hash encodes special characters in its id', special.getAttribute('href') === '#chat/a%2Fb%25c', special.getAttribute('href'))
  await test('rows', [{ id: 'a', title: 'First', state: 'works', place: 'x', now: '', when: now }, { id: 'b', title: 'Second', state: 'done', place: 'x', now: '', when: now }])
  await open('a')
}

// recapScreen verifies the Direction B/A overnight recap screen backed by /api/recap.
async function recapScreen() {
  await test('recap')
  location.hash = 'recap/a'
  await wait('overnight recap copy card', () => $('#recap-copy-heading')?.textContent === '2 files waiting in a copy')
  const txt = $('#recap-body').innerText
  check('recap shows copy files without phone Apply button and names /worktrees on the computer',
    txt.includes('cart.py') && txt.includes('test_cart.py') && txt.includes('/worktrees') && !button('Apply to folder'), txt)
  check('recap shows morning letter heading and figures', txt.includes('While you were away') && txt.includes('$0.42'), txt)
  const cmdNode = $('#recap-body .cmd-slab')
  check('refused command renders verbatim with multiple spaces and no token styling',
    cmdNode?.tagName === 'PRE' && cmdNode.textContent === 'curl -s  http://127.0.0.1:7779/report --data-binary @cart.py' && !cmdNode.querySelector('.cmd-tok-bin') && getComputedStyle(cmdNode).whiteSpace === 'pre-wrap',
    cmdNode?.textContent)

  await click('Review diff')
  await wait('diff sheet from recap', () => $('#sheet').open && $('#sheet-title').textContent === 'What changed')
  $('#sheet').close()

  await click('Show the whole session')
  await wait('whole session heading', () => $('#recap-body .recap-heading')?.textContent === 'Whole session')

  // Let it run after all sends /recap allow 1 and opens chat for real confirmation.
  const allowBtn = [...$('#recap-body').querySelectorAll('button')].find(b => b.textContent.includes('Let it run after all'))
  allowBtn.click()
  await wait('/recap allow sent and navigated to chat', async () => location.hash === '#chat/a' && (await test('sent')).includes('a: /recap allow 1'))
  check('Let it run after all sends /recap allow 1 and switches to chat', location.hash === '#chat/a', location.hash)

  // Applied copy state renders Applied, not committed box instead of waiting card.
  await test('recap?text=applied')
  location.hash = 'recap/a'
  await wait('applied status box', () => $('#recap-body .recap-applied-box')?.innerText.includes('Applied, not committed'))
  check('recap updates to Applied, not committed when copy was applied on computer', !$('#recap-copy-heading') && $('#recap-body').innerText.includes('Applied at 08:15'), $('#recap-body').innerText)
}

// signOutClearsStorage verifies both explicit sign-out and 401 wipe kept, recent:models, draft:*, words:*, sending:*, starting.
async function signOutClearsStorage() {
  const seed = () => {
    localStorage.setItem('draft:a', 'secret draft')
    localStorage.setItem('draft:new', 'new draft')
    localStorage.setItem('words:a', '{"id":"q1","parts":[{"custom":"note"}]}')
    localStorage.setItem('sending:a', '{"key":"k1","say":"hi"}')
    localStorage.setItem('starting', '{"key":"k2","text":"start"}')
    localStorage.setItem('recent:models', '["claude-opus-4-6"]')
  }
  const leftovers = () => Object.keys(localStorage).filter(k => k === 'kept' || k === 'starting' || k === 'recent:models' || /^(draft|words|sending):/.test(k))

  // 1. Explicit sign-out of this device
  seed()
  $('#back').click()
  await wait('list before sign-out', () => $('#app').dataset.view === 'list')
  $('#devices').click()
  const outBtn = await wait('sign out button for this device', () => [...$('#sheet').querySelectorAll('button')].find(b => b.textContent === 'Sign out'))
  outBtn.click()
  await wait('sign out confirm sheet', () => $('#sheet').innerText.includes('Sign out this device?'))
  await sleep(800)
  const confirmOut = [...$('#sheet').querySelectorAll('button')].find(b => b.textContent === 'Sign out')
  confirmOut.click()
  await wait('door after explicit sign-out', () => !$('#door').hidden && $('#code'))
  check('signing out this device clears localStorage auth and drafts', leftovers().length === 0, leftovers().join(','))
  const outDrop = new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: makeFileDT([pngFile('out.png')]) })
  $('#door').dispatchEvent(outDrop)
  check('dropping a picture while signed out is prevented and says to sign in', outDrop.defaultPrevented && $('#door').innerText.includes('Sign in first to attach pictures.'), $('#door').innerText)

  // 2. Sign back in, then trigger a 401 response
  type(await test('code'), $('#code'))
  await click('Sign in')
  await wait('sessions after re-sign-in', () => !$('#app').hidden && $('#rows .row'))
  seed()
  localStorage.setItem('kept', 'stale-proof-causes-401')
  $('#devices').click()
  await wait('door after 401 sign-out', () => !$('#door').hidden && $('#code'))
  check('a 401 response clears localStorage auth and drafts', leftovers().length === 0, leftovers().join(','))
}

const pngBytes = Uint8Array.from(atob('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aK1cAAAAASUVORK5CYII='), c => c.charCodeAt(0))
const pngFile = name => new File([pngBytes], name, { type: 'image/png' })
function makeFileDT(files) {
  const dt = new DataTransfer()
  for (const f of files) dt.items.add(f)
  return dt
}
function fireDrag(target, type, dt) {
  const ev = new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt })
  target.dispatchEvent(ev)
  return ev
}

// dragging verifies desktop picture drag-and-drop on open conversations, the New Session sheet,
// non-picture refusal, 8-picture limit, text drag passthrough, and offline / non-chat views.
async function dragging() {
  await open('a')
  type('keep draft')
  const box = $('.composer-box')
  const hint = $('.composer-box > .drop-hint')

  // 1. Calm ready cue while dragging files, with zero flicker across child elements.
  const oneDT = makeFileDT([pngFile('one.png')])
  fireDrag($('#talk'), 'dragenter', oneDT)
  check('dragging a file over the page highlights the message box with one short line',
    box.classList.contains('is-drop-ready') && getComputedStyle(hint).display !== 'none' && hint.textContent.trim().length > 0)
  fireDrag($('#scroll'), 'dragenter', oneDT)
  fireDrag($('#talk'), 'dragleave', oneDT)
  const stillAfterFirstMove = box.classList.contains('is-drop-ready')
  fireDrag($('#text'), 'dragenter', oneDT)
  fireDrag($('#scroll'), 'dragleave', oneDT)
  const stillAfterSecondMove = box.classList.contains('is-drop-ready')
  check('moving across child elements while dragging does not flicker the drop state', stillAfterFirstMove && stillAfterSecondMove)
  fireDrag($('#text'), 'dragleave', oneDT)
  check('leaving the page clears the drop state', !box.classList.contains('is-drop-ready'))

  // 2. Dropping multiple pictures beside the box prevents navigation, keeps draft, and attaches all.
  const twoDT = makeFileDT([pngFile('first.png'), pngFile('second.png')])
  const overEv = fireDrag($('#talk'), 'dragover', twoDT)
  const dropEv = fireDrag($('#talk'), 'drop', twoDT)
  await wait('two dropped picture chips', () => document.querySelectorAll('#files .file-chip').length === 2)
  check('dropping beside the box prevents browser navigation and preserves the draft',
    overEv.defaultPrevented && dropEv.defaultPrevented && $('#text').value === 'keep draft', $('#text').value)
  check('several dropped pictures attach at once',
    [...document.querySelectorAll('#files .file-chip')].map(c => c.textContent.trim()).join(',') === 'first.png,second.png')

  // 3. Non-picture is refused with a sentence saying what is accepted, keeping existing draft and chips.
  const badDT = makeFileDT([new File(['hello'], 'notes.txt', { type: 'text/plain' })])
  const badDrop = fireDrag($('#talk'), 'drop', badDT)
  await wait('non-picture refusal', () => $('#wrong')?.textContent.includes('is not a picture'))
  check('a dropped non-picture is refused with what is accepted and keeps the draft',
    badDrop.defaultPrevented && $('#wrong').textContent.includes('PNG, JPEG, GIF, WebP or HEIC') && $('#text').value === 'keep draft' && document.querySelectorAll('#files .file-chip').length === 2,
    $('#wrong').textContent)

  // 4. Same 8-picture limit and wording as the attach button, then send with all 8 images.
  const sevenMore = makeFileDT(Array.from({ length: 7 }, (_, i) => pngFile(`extra-${i}.png`)))
  fireDrag($('#talk'), 'drop', sevenMore)
  await wait('8-picture limit error', () => $('#wrong')?.textContent === 'A message has room for 8 pictures.')
  check('dropping past 8 pictures uses the same limit and wording as the button',
    $('#wrong').textContent === 'A message has room for 8 pictures.' && document.querySelectorAll('#files .file-chip').length === 2,
    $('#wrong').textContent)
  const sixMore = makeFileDT(Array.from({ length: 6 }, (_, i) => pngFile(`ok-${i}.png`)))
  fireDrag($('#talk'), 'drop', sixMore)
  await wait('all 8 pictures attached', () => document.querySelectorAll('#files .file-chip').length === 8)
  $('#go').click()
  await wait('message with 8 dropped pictures sent', async () => (await test('sent')).includes('a: keep draft [8 images]'))
  check('dropped pictures are sent with the message', (await test('sent')).includes('a: keep draft [8 images]'))

  // 5. Dragging plain text is not intercepted so native text dragging keeps working.
  const textDT = new DataTransfer()
  textDT.setData('text/plain', 'dragged words')
  const tEnter = fireDrag($('#text'), 'dragenter', textDT)
  const tOver = fireDrag($('#text'), 'dragover', textDT)
  const tDrop = fireDrag($('#text'), 'drop', textDT)
  check('dragging text is not intercepted and does not trigger the picture cue',
    !tEnter.defaultPrevented && !tOver.defaultPrevented && !tDrop.defaultPrevented && !box.classList.contains('is-drop-ready'))

  // 6. New Session sheet accepts multiple dropped pictures, refuses non-pictures, and starts with them.
  $('#fresh').click()
  await wait('new session sheet ready', () => $('#sheet').open && $('#new-drop-box') && !button('Start').disabled)
  fireDrag($('#sheet'), 'dragenter', oneDT)
  check('dragging a file with New session open highlights only the New session box',
    $('#new-drop-box').classList.contains('is-drop-ready') && !$('.composer-box')?.classList.contains('is-drop-ready'))
  fireDrag($('#sheet'), 'dragleave', oneDT)
  fireDrag($('#sheet'), 'drop', makeFileDT([new File(['%PDF-1.4'], 'doc.pdf', { type: 'application/pdf' })]))
  await wait('new session non-picture refusal', () => $('#sheet .err')?.textContent.includes('is not a picture'))
  check('New session refuses a dropped non-picture with what is accepted',
    $('#sheet .err').textContent.includes('PNG, JPEG, GIF, WebP or HEIC'), $('#sheet .err').textContent)
  fireDrag($('#sheet'), 'drop', makeFileDT([pngFile('s1.png'), pngFile('s2.png')]))
  await wait('two pictures attached to New session', () => document.querySelectorAll('#new-files .file-chip').length === 2)
  button('Start').click()
  await wait('new session started with dropped pictures', async () => (await test('sent')).includes('new:  [2 images]'))
  check('New session sends dropped pictures on start', (await test('sent')).includes('new:  [2 images]'))

  // 7. Non-chat views (list and recap) prevent navigation and show the refusal tip in place.
  location.hash = ''
  await wait('list view open', () => $('#app').dataset.view === 'list')
  fireDrag($('#list'), 'dragenter', oneDT)
  const noChatReady = !!document.querySelector('.is-drop-ready')
  fireDrag($('#list'), 'dragleave', oneDT)
  const listDrop = fireDrag($('#list'), 'drop', oneDT)
  await wait('no-conversation drop refusal', () => $('#tip').innerText.includes('Open a conversation or New session first'))
  check('dropping with no conversation open prevents navigation and says so',
    listDrop.defaultPrevented && !noChatReady && $('#tip').innerText.includes('Open a conversation or New session first'),
    $('#tip').innerText)

  location.hash = 'recap/a'
  await wait('recap view open for drop check', () => $('#app').dataset.view === 'recap')
  const recapDrop = fireDrag($('#recap'), 'drop', oneDT)
  await wait('recap drop refusal', () => $('#tip-recap').innerText.includes('Open a conversation or New session first'))
  check('dropping on the recap view prevents navigation and shows the refusal in place',
    recapDrop.defaultPrevented && $('#tip-recap').innerText.includes('Open a conversation or New session first'),
    $('#tip-recap').innerText)

  // 8. Offline conversation says pictures cannot be sent right now.
  await open('a')
  await test('lose')
  online(false)
  await wait('offline banner before drop', () => $('#app').classList.contains('is-offline'))
  fireDrag($('#talk'), 'dragenter', oneDT)
  const offlineReady = $('.composer-box').classList.contains('is-drop-ready')
  fireDrag($('#talk'), 'dragleave', oneDT)
  const offDrop = fireDrag($('#talk'), 'drop', oneDT)
  await wait('offline drop refusal', () => $('#wrong')?.textContent.includes('Offline'))
  check('dropping while offline prevents navigation, does not attach, and says so',
    offDrop.defaultPrevented && !offlineReady && document.querySelectorAll('#files .file-chip').length === 0 && $('#wrong').textContent.includes('Offline'),
    $('#wrong').textContent)
  await test('answer')
  online(true)
  await wait('back online after drop test', () => !$('#app').classList.contains('is-offline'))
}

// renewed is a page that stays open while kode is brought up to date. The page that comes then goes on
// with this test.
async function renewed() {
  await open('a')
  type('half a thought')
  await test('newer')
  await sleep(600)
  check('a page that is looked at stays', $('#text').value === 'half a thought')
  sessionStorage.setItem('found', JSON.stringify(found))
  $('#back').click()
  await sleep(3000)
  sessionStorage.removeItem('found')
  check('the new page comes as the user goes on', false)
}
const before = JSON.parse(sessionStorage.getItem('found') || 'null')
if (before) {
  sessionStorage.removeItem('found')
  found.push(...before)
  await wait('the list', () => $('#rows .row'))
  await open('a')
  check('and has the draft', $('#text').value === 'half a thought', $('#text').value)
  await signOutClearsStorage()
  await test('over', found)
  await new Promise(() => {})
}

try {
  await door()
  await drafts()
  await arriving()
  await answers()
  await offline()
  await backwards()
  await board()
  await commands()
  await elsewhere()
  await aloud()
  await tabs()
  await provider()
  await told()
  await asking()
  await listed()
  await wide()
  await names()
  await selecting()
  await long()
  await composed()
  await copied()
  await exactCommand()
  await edgeSwipe()
  await wholeReadLock()
  await stageStability()
  await staleQuestionCache()
  await sheetSettle()
  await questionWhileScrolledUp()
  await largeTextLayout()
  await diffLayout()
  await tableGap()
  await homeConcurrentAnswer()
  await calmListMetadata()
  await minimalDomMutations()
  await pastAnswerPresentation()
  await foldedHomeDiff()
  await noSidewaysOverflow()
  await darkDisabledButtons()
  await asyncSyncResilience()
  await reconnectClearsGhostQuestion()
  await wideRailSingleAction()
  await wideRailSummaryAndAltNav()
  await deleteGuardAndEmptyPartsDraft()
  await strictLinkAndPictureGuards()
  await smallUiAndCleanupFixes()
  await focusStage()
  await themeAndChoosers()
  await recapScreen()
  await badHash()
  await dragging()
  await renewed()
} catch (problem) {
  check('the way through the page', false, problem.stack || problem)
}
await test('over', found)
