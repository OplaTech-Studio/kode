// How the page talks to kode. An answer is what kode said, and a Problem what went wrong, in
// words for the user.

export class Problem extends Error {
  constructor(code, text, left) {
    super(text)
    this.code = code
    this.left = left
  }
}

// signedOut is called once kode does not know this device any more.
let signedOut = () => {}
export const onSignedOut = f => { signedOut = f }

// What kode gave this page to keep when it signed in. The cookie goes to every port of the
// computer, and this only to kode.
export const kept = () => localStorage.getItem('kept') || ''
export const keep = text => localStorage.setItem('kept', text)

export async function ask(path, body, { quietly = false, time = 30000, last = false } = {}) {
  const headers = { 'Kode-Page': kept() }
  const options = body === undefined ? { headers } : { method: 'POST', headers: { ...headers, 'Content-Type': 'application/json' }, body: JSON.stringify(body) }
  let answer, said
  try {
    answer = await fetch('/api/' + path, { ...options, keepalive: last, signal: AbortSignal.timeout(time) })
    said = await answer.json()
  } catch {
    throw new Problem('lost', 'kode does not answer. Is the computer awake, and kode web still running?')
  }
  if (answer.ok) return said
  if (answer.status === 401 && !quietly) signedOut()
  throw new Problem(said.code, said.text || 'That did not work.', said.left)
}
