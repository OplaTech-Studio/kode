// What the user attaches to a message, and the key by which kode knows a message that comes twice.

const maxSide = 2048, maxFileText = 100 * 1024, maxPictures = 8

export function newKey() {
  const bytes = crypto.getRandomValues(new Uint8Array(16))
  return Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('')
}

const readAs = blob => new Promise((done, fail) => {
  const r = new FileReader()
  r.onload = () => done(r.result.slice(r.result.indexOf(',') + 1))
  r.onerror = () => fail(r.error)
  r.readAsDataURL(blob)
})

// picture makes a JPEG of a photo, at the size that a model looks at. A phone turns its own
// kinds, such as HEIC, into one that way.
async function picture(file) {
  const url = URL.createObjectURL(file)
  try {
    const image = new Image()
    image.src = url
    await image.decode()
    const share = Math.min(1, maxSide / Math.max(image.naturalWidth, image.naturalHeight))
    if (share === 1 && /^image\/(png|jpeg|gif|webp)$/.test(file.type) && file.size < 3 << 20) return { name: file.name, data: await readAs(file) }
    const canvas = document.createElement('canvas')
    canvas.width = Math.round(image.naturalWidth * share)
    canvas.height = Math.round(image.naturalHeight * share)
    canvas.getContext('2d').drawImage(image, 0, 0, canvas.width, canvas.height)
    const blob = await new Promise(done => canvas.toBlob(done, 'image/jpeg', .88))
    return { name: file.name, data: await readAs(blob) }
  } finally {
    URL.revokeObjectURL(url)
  }
}

export const isPicture = file => !!(file && (file.type.startsWith('image/') || /\.(png|jpe?g|gif|webp|heic|heif)$/i.test(file.name)))

// attached reads the files that the user has picked: pictures, and texts, which go into the
// message. The error says which one does not work, and why.
export async function attached(files, before, { picturesOnly = false } = {}) {
  const out = []
  for (const file of files) {
    if (isPicture(file)) {
      if (before.concat(out).filter(a => a.data).length >= maxPictures) throw new Error(`A message has room for ${maxPictures} pictures.`)
      try {
        out.push(await picture(file))
      } catch {
        throw new Error(`This browser cannot open ${file.name}.`)
      }
      continue
    }
    if (picturesOnly) throw new Error(`${file.name || 'That file'} is not a picture. Drop PNG, JPEG, GIF, WebP or HEIC pictures.`)
    if (file.size > maxFileText) throw new Error(`${file.name} is larger than 100 KB. Put it into the folder of the session instead.`)
    const text = await file.text()
    if (text.includes('\0')) throw new Error(`${file.name} is neither a picture nor a text.`)
    out.push({ name: file.name, text })
  }
  return out
}

// withFiles is the message with the texts that are attached to it.
export function withFiles(text, files) {
  const parts = files.filter(f => f.text !== undefined).map(f => {
    let fence = '```'
    while (f.text.includes(fence)) fence += '`'
    return `${f.name}:\n${fence}\n${f.text.replace(/\n$/, '')}\n${fence}`
  })
  return [text, ...parts].filter(Boolean).join('\n\n')
}
