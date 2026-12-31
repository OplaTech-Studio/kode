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

export async function ask(path, body, { quietly = false, time = 30000 } = {}) {
  const options = body === undefined ? {} : { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }
  let answer, said
  try {
    answer = await fetch('/api/' + path, { ...options, signal: AbortSignal.timeout(time) })
    said = await answer.json()
  } catch {
    throw new Problem('lost', 'kode does not answer. Is the computer awake, and kode web still running?')
  }
  if (answer.ok) return said
  if (answer.status === 401 && !quietly) signedOut()
  throw new Problem(said.code, said.text || 'That did not work.', said.left)
}
