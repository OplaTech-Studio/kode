// How the page talks to kode. An answer is what kode said, and a Problem what went wrong, in
// words for the user.

export class Problem extends Error {
  constructor(code, text, more) {
    super(text)
    this.code = code
    this.left = more?.left
    this.more = more
  }
}

// signedOut is called once kode does not know this device any more.
let signedOut = () => {}
export const onSignedOut = f => { signedOut = f }

// What kode gave this page to keep when it signed in. The cookie goes to every port of the
// computer, and this only to kode.
export const kept = () => localStorage.getItem('kept') || ''
export const keep = text => localStorage.setItem('kept', text)
// forget clears auth proof and session drafts from localStorage when this device signs out.
export function forget() {
  for (const key of Object.keys(localStorage)) {
    if (key === 'kept' || key === 'starting' || key === 'recent:models' || /^(draft|words|sending):/.test(key)) localStorage.removeItem(key)
  }
}

// slow is called when kode takes long to answer: the computer may be asleep.
let slow = () => {}
export const onSlow = f => { slow = f }

// noAnswer is why nothing came back. Who opened this page may have begun it in a session of kode or
// with kode web, so the words are true for both. What takes too long may only be much work.
const noAnswer = late => !navigator.onLine ? 'This device has no network.' : late ? 'No answer came in time. kode may be busy, or the computer asleep.' : 'kode does not answer. Is the computer awake, and connected?'

const sentence = text => text[0].toUpperCase() + text.slice(1)

// ask gives up after time. last is for a page that goes away, and large for what takes long to send.
export async function ask(path, body, { quietly = false, time = 30000, last = false, large = false } = {}) {
  const headers = { 'Kode-Page': kept() }
  const options = body === undefined ? { headers } : { method: 'POST', headers: { ...headers, 'Content-Type': 'application/json' }, body: JSON.stringify(body) }
  const late = large || quietly ? 0 : setTimeout(slow, 4000)
  let answer, said
  try {
    answer = await fetch('/api/' + path, { ...options, keepalive: last, signal: AbortSignal.timeout(time) })
    said = await answer.json()
  } catch (problem) {
    throw new Problem('lost', noAnswer(problem.name === 'TimeoutError'))
  } finally {
    clearTimeout(late)
  }
  if (answer.ok) return said
  if (answer.status === 401 && !quietly) { forget(); signedOut() }
  throw new Problem(said.code, sentence(said.text || 'That did not work.'), said)
}
