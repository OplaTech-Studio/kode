// The small parts that every view uses. Nothing here or elsewhere makes HTML out of text:
// what a model, a file or a person wrote goes into the page as text only.

import axolotls from './axolotls.js'
import { onSheetHidden, onSheetShown } from './keyboard.js'

export const $ = (what, from = document) => from.querySelector(what)
export const calm = matchMedia('(prefers-reduced-motion: reduce)')
export const wide = matchMedia('(min-width: 900px)')
export const tall = matchMedia('(min-height: 560px)')
export const mouse = matchMedia('(pointer: fine)')

// Theme preference (system / light / dark), persisted in localStorage.
export function getTheme() {
  const saved = localStorage.getItem('theme')
  return saved === 'light' || saved === 'dark' ? saved : 'system'
}

export function applyTheme(mode = getTheme()) {
  const root = document.documentElement
  if (mode === 'light' || mode === 'dark') {
    root.setAttribute('data-theme', mode)
    localStorage.setItem('theme', mode)
  } else {
    root.removeAttribute('data-theme')
    localStorage.removeItem('theme')
  }
  const metas = document.querySelectorAll('meta[name="theme-color"]')
  metas.forEach(m => {
    const media = m.getAttribute('media') || ''
    if (mode === 'light') m.setAttribute('content', '#f6f5f0')
    else if (mode === 'dark') m.setAttribute('content', '#101110')
    else m.setAttribute('content', media.includes('dark') ? '#101110' : '#f6f5f0')
  })
}
applyTheme()

// named puts the name of a session into e. What kode has added to it because another one is called the
// same, such as " · 23:45", stands at the end and is never cut.
export function named(e, name) {
  if (e.textContent === name) return
  const [, rest, own] = /^(.+)( · [^·]{1,9})$/s.exec(name) || [0, name, '']
  e.replaceChildren(el('span', { class: 'cut', text: rest }), ...own ? [el('span', { text: own })] : [])
  e.title = name
}

// shortModelName strips a provider prefix (e.g. "anthropic/claude-sonnet" -> "claude-sonnet") for compact labels.
export function shortModelName(name) {
  const s = String(name || '')
  const i = s.indexOf('/')
  return i > 0 ? s.slice(i + 1) : s
}

let stopped = 0 // since when it is known that the computer does not answer, 0 while it does
export const clock = () => stopped || Date.now()
export const unheardOf = () => stopped > 0
export const was = text => text.replace(/^goes on/, 'was to go on').replace(/^looks again/, 'was to look again').replace(/^asks again/, 'was asking again')
export const pastTense = text => (text || 'Working').replace(/^(?=[A-Z][a-z]+ing\b)./, c => 'Was ' + c.toLowerCase())
export const stopClock = yes => { stopped = yes ? stopped || Date.now() : 0 }

export const until = at => {
  const s = Math.max(0, Math.ceil((at - clock()) / 1000))
  if (s >= 3600) {
    const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), r = s % 60
    return `in ${h}h ${String(m).padStart(2, '0')}m ${String(r).padStart(2, '0')}s`
  }
  if (s >= 60) return `in ${Math.floor(s / 60)}m ${String(s % 60).padStart(2, '0')}s`
  return s ? `in ${s} ${s === 1 ? 'second' : 'seconds'}` : 'now'
}

export const asksAgain = said => {
  const [, why] = /^asks again(?: at [\d:]+)?: (.*)/s.exec(said) || []
  return why && why[0].toUpperCase() + why.slice(1)
}

// composes is a key of an input method in the middle of a word. Safari calls the one that ends the word an
// ordinary enter, and tells it only by this old number.
export const composes = e => e.isComposing || e.keyCode === 229

// sends listens for the keys that send what is written: enter where there is a keyboard, and
// with ctrl or cmd everywhere.
export const sends = act => e => {
  if (e.key !== 'Enter' || composes(e) || !(e.ctrlKey || e.metaKey) && (e.shiftKey || !mouse.matches)) return
  e.preventDefault()
  act()
}

export function el(tag, props = {}, ...children) {
  const e = document.createElement(tag)
  for (const [name, value] of Object.entries(props)) {
    if (value === false || value === null || value === undefined) continue
    if (name.startsWith('on')) e.addEventListener(name.slice(2), value)
    else if (name === 'class') e.className = value
    else if (name === 'text') e.textContent = value
    else if (name === 'value') e.value = value
    else e.setAttribute(name, value === true ? '' : value)
  }
  e.append(...children.flat().filter(c => c !== null && c !== undefined && c !== false))
  return e
}

export const svg = (tag, props = {}, ...children) => {
  const e = document.createElementNS('http://www.w3.org/2000/svg', tag)
  for (const [name, value] of Object.entries(props)) if (value !== null && value !== undefined) e.setAttribute(name, value)
  e.append(...children)
  return e
}

const paths = {
  back: ['M15 5l-7 7 7 7'], plus: ['M12 5v14', 'M5 12h14'], send: ['M12 19V6', 'M6 11l6-6 6 6'],
  next: ['M9 6l6 6-6 6'], chevron: ['M9 6l6 6-6 6'], down: ['M6 9l6 6 6-6'],
  yes: ['M5 12.5l4.5 4.5L19 7.5'], check: ['M5 12.5l4.5 4.5L19 7.5'],
  no: ['M6 6l12 12', 'M18 6L6 18'], close: ['M6 6l12 12', 'M18 6L6 18'],
  more: ['M5 12h.01', 'M12 12h.01', 'M19 12h.01'], stop: ['M7 7h10v10H7z'],
  sliders: ['M4 8h16', 'M4 16h16', 'M9 5v6', 'M15 13v6'],
  search: ['M11 4a7 7 0 1 0 0 14a7 7 0 0 0 0-14z', 'M20 20l-4.2-4.2'],
  image: ['M4 6h16v12H4z', 'M8.5 10.5h.01', 'M4 16l4.5-4.5 3.5 3.5 2.5-2.5L20 18'],
  file: ['M7 4h7l4 4v12H7z', 'M14 4v4h4'],
  retry: ['M4 12a8 8 0 0 1 13.7-5.6L20 8.5', 'M20 4v4.5h-4.5', 'M20 12a8 8 0 0 1-13.7 5.6L4 15.5'],
  chat: ['M5 6.5h14v9H11l-4 3.5v-3.5H5z'],
  computer: ['M5 5h14v10H5z', 'M3 19h18'],
  copy: ['M9 9h10v10H9z', 'M15 5H5v10'],
  device: ['M9.5 3h5A2.5 2.5 0 0 1 17 5.5v13a2.5 2.5 0 0 1-2.5 2.5h-5A2.5 2.5 0 0 1 7 18.5v-13A2.5 2.5 0 0 1 9.5 3z', 'M11 18h2'],
}
export const icon = (name, size = '') => svg('svg', { class: `ic i i-${name}${size ? ' ' + size : ''}`, viewBox: '0 0 24 24', 'aria-hidden': 'true' }, ...(paths[name] || []).map(d => svg('path', { d })))

// Fallback 32x16 large axolotl frames until server exports axolotls.welcome / welcome_* frames.
const largeFallback = {
  idle: [
    '..G.......DDDDDDDDDDDD.......G..', '..GG....DDDDDDDDDDDDDDDD....GG..', '...GG..DDPPPPPPPPPPPPPPDD..GG...', '....GGDDPPPPPPPPPPPPPPPPDDGG....',
    'GG..GGPPPPPPPPPPPPPPPPPPPPGG..GG', 'GGGGGPPPPPPPPPPPPPPPPPPPPPPGGGGG', '...GPPPPWEPPPPPPPPPPPPWEPPPPG...', '..GGPPPPEEPPPPPPPPPPPPEEPPPPGG..',
    '.GG.PPPPEEPPPPPPPPPPPPEEPPPP.GG.', '.G..PCCPPPPPPPEPPEPPPPPPPCCP..G.', '....PCCPPPPPPPPEEPPPPPPPPCCP....', '.....PPPPPPPPPPPPPPPPPPPPPP.....',
    '...PPPPPPPPPPPPPPPPPPPPPPPPPP...', '..PPPP.PPPPPPPPPPPPPPPPPP.PPPP..', '..PP...PPPPPPPPPPPPPPPPPP...PP..', '.......PPP..PPPPPPPP..PPP.......',
  ],
  blink: [
    '..G.......DDDDDDDDDDDD.......G..', '..GG....DDDDDDDDDDDDDDDD....GG..', '...GG..DDPPPPPPPPPPPPPPDD..GG...', '....GGDDPPPPPPPPPPPPPPPPDDGG....',
    'GG..GGPPPPPPPPPPPPPPPPPPPPGG..GG', 'GGGGGPPPPPPPPPPPPPPPPPPPPPPGGGGG', '...GPPPPPPPPPPPPPPPPPPPPPPPPG...', '..GGPPPPPPPPPPPPPPPPPPPPPPPPGG..',
    '.GG.PPPEEEPPPPPPPPPPPPEEEPPP.GG.', '.G..PCCPPPPPPPEPPEPPPPPPPCCP..G.', '....PCCPPPPPPPPEEPPPPPPPPCCP....', '.....PPPPPPPPPPPPPPPPPPPPPP.....',
    '...PPPPPPPPPPPPPPPPPPPPPPPPPP...', '..PPPP.PPPPPPPPPPPPPPPPPP.PPPP..', '..PP...PPPPPPPPPPPPPPPPPP...PP..', '.......PPP..PPPPPPPP..PPP.......',
  ],
  happy: [
    '..G.......DDDDDDDDDDDD.......G..', 'Y.GG....DDDDDDDDDDDDDDDD....GG.Y', '...GG..DDPPPPPPPPPPPPPPDD..GG...', '....GGDDPPPPPPPPPPPPPPPPDDGG....',
    'GG..GGPPPPPPPPPPPPPPPPPPPPGG..GG', 'GGGGGPPPPPPPPPPPPPPPPPPPPPPGGGGG', '...GPPPPEPPPPPPPPPPPPPPEPPPPG...', '..GGPPPEPEPPPPPPPPPPPPEPEPPPGG..',
    '.GG.PPPPPPPPPPPPPPPPPPPPPPPP.GG.', '.G..PCCPPPPPPPEEEEPPPPPPPCCP..G.', '.Y..PCCPPPPPPPPEEPPPPPPPPCCP..Y.', '.....PPPPPPPPPPPPPPPPPPPPPP.....',
    '...PPPPPPPPPPPPPPPPPPPPPPPPPP...', '..PPPP.PPPPPPPPPPPPPPPPPP.PPPP..', '..PP...PPPPPPPPPPPPPPPPPP...PP..', '.......PPP..PPPPPPPP..PPP.......',
  ],
  alert: [
    '..R.......DDDDDDDDDDDD.......R..', '..RR....DDDDDDDDDDDDDDDD....RR..', '...RR..DDPPPPPPPPPPPPPPDD..RR...', '....RRDDPPPPPPPPPPPPPPPPDDRR....',
    'RR..RRPPPPPPPPPPPPPPPPPPPPRR..RR', 'RRRRRPPPEEEPPPPPPPPPPPEEEPPPRRRR', '...RPPPPWEPPPPPPPPPPPPWEPPPPR...', '..RRPPPPEEPPPPPPPPPPPPEEPPPPRR..',
    '.RR.PPPPPPPPPPPPPPPPPPPPPPPP.RR.', '.R..PPPPPPPPPPPPPPPPPPPPPPPP..R.', '....PPPPPPPPPPPEEEEPPPPPPPPP....', '.....PPPPPPPPPPPPPPPPPPPPPP.....',
    '...PPPPPPPPPPPPPPPPPPPPPPPPPP...', '..PPPP.PPPPPPPPPPPPPPPPPP.PPPP..', '..PP...PPPPPPPPPPPPPPPPPP...PP..', '.......PPP..PPPPPPPP..PPP.......',
  ],
  sleep: [
    '..G.......DDDDDDDDDDDD.....Y.G..', '..GG....DDDDDDDDDDDDDDDD....GG.Y', '...GG..DDPPPPPPPPPPPPPPDD..GG...', '....GGDDPPPPPPPPPPPPPPPPDDGG....',
    'GG..GGPPPPPPPPPPPPPPPPPPPPGG..GG', 'GGGGGPPPPPPPPPPPPPPPPPPPPPPGGGGG', '...GPPPPPPPPPPPPPPPPPPPPPPPPG...', '..GGPPPEEEPPPPPPPPPPPPEEEPPPGG..',
    '.GG.PPPPPPPPPPPPPPPPPPPPPPPP.GG.', '.G..PPPPPPPPPPPPEEPPPPPPPPPP..G.', '....PPPPPPPPPPPPPPPPPPPPPPPP....', '.....PPPPPPPPPPPPPPPPPPPPPP.....',
    '...PPPPPPPPPPPPPPPPPPPPPPPPPP...', '..PPPP.PPPPPPPPPPPPPPPPPP.PPPP..', '..PP...PPPPPPPPPPPPPPPPPP...PP..', '.......PPP..PPPPPPPP..PPP.......',
  ],
  typing_a: [
    '..G.......DDDDDDDDDDDD.......G..', '..GG....DDDDDDDDDDDDDDDD....GG..', '...GG..DDPPPPPPPPPPPPPPDD..GG...', '....GGDDPPPPPPPPPPPPPPPPDDGG....',
    'GG..GGPPPPPPPPPPPPPPPPPPPPGG..GG', 'GGGGGPPPPPPPPPPPPPPPPPPPPPPGGGGG', '...GPPPPWEPPPPPPPPPPPPWEPPPPG...', '..GGPPPPEEPPPPPPPPPPPPEEPPPPGG..',
    '.GG.PPPPEEPPPPPPPPPPPPEEPPPP.GG.', '.G..PCCPPPPPPPEPPEPPPPPPPCCP..G.', '....PCCPPPPPPPPEEPPPPPPPPCCP....', '.....PPPPPPPPPPPPPPPPPPPPPP.....',
    '...PPPPPPPPPPPPPPPPPPPPPPPPPP...', '..PPPP.PPPPPPPPPPPPPPPPPP.PPPP..', '..PP...PPPPPPPPPPPPPPPPPP.......', '.......PPP..PPPPPPPP......PPP...',
  ],
  typing_b: [
    '..G.......DDDDDDDDDDDD.......G..', '..GG....DDDDDDDDDDDDDDDD....GG..', '...GG..DDPPPPPPPPPPPPPPDD..GG...', '....GGDDPPPPPPPPPPPPPPPPDDGG....',
    'GG..GGPPPPPPPPPPPPPPPPPPPPGG..GG', 'GGGGGPPPPPPPPPPPPPPPPPPPPPPGGGGG', '...GPPPPWEPPPPPPPPPPPPWEPPPPG...', '..GGPPPPEEPPPPPPPPPPPPEEPPPPGG..',
    '.GG.PPPPEEPPPPPPPPPPPPEEPPPP.GG.', '.G..PCCPPPPPPPEPPEPPPPPPPCCP..G.', '....PCCPPPPPPPPEEPPPPPPPPCCP....', '.....PPPPPPPPPPPPPPPPPPPPPP.....',
    '...PPPPPPPPPPPPPPPPPPPPPPPPPP...', '..PPPP.PPPPPPPPPPPPPPPPPP.PPPP..', '.......PPPPPPPPPPPPPPPPPP...PP..', '...PPP......PPPPPPPP..PPP.......',
  ],
}

const fullInk = (look = null) => {
  const base = { R: '#D9433B', ...axolotls.ink }
  if (look !== null && look !== undefined && look !== '' && axolotls.looks?.length) {
    const idx = Number(look)
    if (Number.isInteger(idx) && idx >= 0) return { ...base, ...axolotls.looks[idx % axolotls.looks.length] }
  }
  return base
}

function largeFrame(name) {
  const alt = { sleep: 'sleeping', sleeping: 'sleep', error: 'alert', alert: 'error', stuck: 'alert' }[name]
  return axolotls.large?.[name] || (alt && axolotls.large?.[alt]) ||
    axolotls.welcome?.[name] || (alt && axolotls.welcome?.[alt]) ||
    axolotls.frames?.['welcome_' + name] || (alt && axolotls.frames?.['welcome_' + alt]) ||
    largeFallback[name] || (alt && largeFallback[alt]) || largeFallback.idle
}

function miniFrame(name) {
  const alt = { sleep: 'sleeping', alert: 'error' }[name]
  return axolotls.frames?.[name] || (alt && axolotls.frames?.[alt]) || axolotls.frames?.idle || largeFallback.idle
}

const spot = (rows, ink) => svg('svg', { viewBox: `0 0 ${Math.max(...rows.map(row => row.replace(/\.+$/, '').length))} ${rows.length}`, 'shape-rendering': 'crispEdges', 'aria-hidden': 'true' },
  ...rows.flatMap((row, y) => [...row.matchAll(/([A-Z])\1*/g)].map(run => svg('rect', { x: run.index, y, width: run[0].length + .03, height: 1.03, fill: ink[run[1]] || '#FFA7BE' }))))

export function draw(e, look = e.dataset.look) {
  const large = e.dataset.scale === 'large'
  e.replaceChildren(spot(large ? largeFrame(look) : miniFrame(look), fullInk(e.dataset.lookId)))
}

export const pet = (look, pose) => {
  const f = axolotls.frames, rows = f[pose + '_a'] ? [f[pose + '_a'], f[pose + '_b']] : [f[pose] || f.idle]
  return el('span', { class: 'pet' + (rows[1] ? ' moves' : '') }, ...rows.map(r => spot(r, fullInk(look))))
}

export function makeAxo(mood = 'idle', sizeClass = 'axo-perch', look = null) {
  const large = sizeClass === 'axo-perch' || sizeClass === 'axo-calm'
  const norm = mood === 'error' ? 'alert' : mood
  const frameName = norm === 'typing' ? 'typing_a' : norm === 'stuck' ? (large ? 'alert' : 'stuck') : norm
  const e = el('span', {
    class: `axo-wrap axolotl ${sizeClass}`,
    'data-mood': norm,
    'data-look': frameName,
    'data-look-id': look !== null && look !== undefined ? String(look) : null,
    'data-scale': large ? 'large' : 'mini',
  })
  e.replaceChildren(spot(large ? largeFrame(frameName) : miniFrame(frameName), fullInk(look)))
  return e
}

export const axolotl = (look = 'idle') => makeAxo(look, 'axo-inline')

let typingPhase = false
setInterval(() => {
  if (calm.matches || document.hidden || unheardOf()) return
  typingPhase = !typingPhase
  document.querySelectorAll('.axo-wrap[data-mood="typing"]').forEach(w => {
    const large = w.dataset.scale === 'large'
    const frame = typingPhase ? 'typing_b' : 'typing_a'
    w.replaceChildren(spot(large ? largeFrame(frame) : miniFrame(frame), fullInk(w.dataset.lookId)))
  })
}, 340)

setInterval(() => {
  if (calm.matches || document.hidden || unheardOf()) return
  const all = [...document.querySelectorAll('.axo-wrap[data-mood="idle"]')]
  if (!all.length) return
  all.forEach(w => w.replaceChildren(spot(w.dataset.scale === 'large' ? largeFrame('blink') : miniFrame('blink'), fullInk(w.dataset.lookId))))
  setTimeout(() => all.forEach(w => {
    if (w.isConnected && w.dataset.mood === 'idle') w.replaceChildren(spot(w.dataset.scale === 'large' ? largeFrame('idle') : miniFrame('idle'), fullInk(w.dataset.lookId)))
  }), 155)
}, 3900)

export function announce(msg) {
  const region = $('#aloud')
  if (!region) return
  region.textContent = ''
  requestAnimationFrame(() => { region.textContent = msg })
}

// Horizontal scroll edge fade observer
export function updateHScrollFade(node) {
  if (!node) return
  const moreLeft = node.scrollLeft > 2
  const moreRight = node.scrollWidth - node.clientWidth - node.scrollLeft > 2
  node.classList.toggle('goes-left', moreLeft)
  node.classList.toggle('goes-right', moreRight)
}
const hscrollRO = new ResizeObserver(entries => entries.forEach(entry => updateHScrollFade(entry.target)))
export function wireHScrollFades(root = document) {
  root.querySelectorAll('.code-pre, .wide-one, .diff-slab, .cmd-slab').forEach(node => {
    if (!node.dataset.hscrollWired) {
      node.dataset.hscrollWired = '1'
      node.addEventListener('scroll', () => updateHScrollFade(node), { passive: true })
      hscrollRO.observe(node)
    }
    updateHScrollFade(node)
  })
}

// Native <dialog> bottom sheet with drag-to-dismiss on phone and Safari closedby="any" fallback.
let afterSheetClose = null
let earlyTimer = 0
const sheetEl = () => $('#sheet')

function runSheetClose() {
  const cb = afterSheetClose
  afterSheetClose = null
  cb?.()
}

export function closeSheet() {
  const d = sheetEl()
  if (!d?.open) return
  d.getAnimations().forEach(a => a.cancel())
  d.returnValue = ''
  d.close()
  onSheetHidden()
  runSheetClose()
}

function clearEarly() {
  clearTimeout(earlyTimer)
  earlyTimer = 0
  $('#sheet-body')?.classList.remove('early')
}

export function settleSheet() {
  clearEarly()
  const body = $('#sheet-body')
  if (!body) return
  body.classList.add('early')
  earlyTimer = setTimeout(() => {
    earlyTimer = 0
    body.classList.remove('early')
  }, settle)
}

export function sheet(title, ...content) {
  const d = sheetEl(), body = $('#sheet-body')
  const titleEl = $('#sheet-title'), closeBtn = $('#sheet-close')
  clearEarly()
  afterSheetClose = null
  if (titleEl) titleEl.textContent = title
  if (closeBtn && !closeBtn.childElementCount) {
    closeBtn.append(icon('close'))
    closeBtn.onclick = () => closeSheet()
  }
  body.replaceChildren(...content.flat().filter(c => c !== null && c !== undefined && c !== false))
  body.scrollTop = 0
  d.returnValue = ''
  onSheetShown(d)
  if (!d.open) d.showModal()
  if (!d.querySelector('[autofocus]')) titleEl?.focus({ preventScroll: true })
  return d
}

export function onSheetClose(cb) { afterSheetClose = cb }

export function initSheetGestures() {
  const d = sheetEl()
  if (!d || d.dataset.gestured) return
  d.dataset.gestured = '1'
  const closeBtn = $('#sheet-close')
  if (closeBtn && !closeBtn.childElementCount) {
    closeBtn.append(icon('close'))
    closeBtn.onclick = () => closeSheet()
  }
  d.addEventListener('close', () => {
    if (d.open) return
    d.style.pointerEvents = ''
    d.getAnimations().forEach(a => a.cancel())
    d.returnValue = ''
    onSheetHidden()
    runSheetClose()
  })
  if (!('closedBy' in HTMLDialogElement.prototype)) {
    const outside = e => {
      const r = d.getBoundingClientRect()
      return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom
    }
    let downOut = false
    d.addEventListener('pointerdown', e => { downOut = outside(e) })
    d.addEventListener('pointerup', e => { if (downOut && outside(e)) closeSheet() })
  }
  let dragging = false, startY = 0, baseOffset = 0, lastY = 0, lastT = 0, vy = 0, currentDy = 0, dragAnim = null
  const setDragY = y => {
    dragAnim?.cancel()
    dragAnim = d.animate([{ transform: `translateY(${y}px)` }, { transform: `translateY(${y}px)` }], { duration: 1, fill: 'forwards' })
  }
  d.addEventListener('pointerdown', e => {
    if (!d.open || (wide.matches && tall.matches && mouse.matches)) return
    if (!e.target.closest('#sheet-grab, #sheet-drag-head') || e.target.closest('button')) return
    const m = new DOMMatrixReadOnly(getComputedStyle(d).transform)
    baseOffset = m.m42 || 0
    d.getAnimations().forEach(a => a.cancel())
    dragAnim = null
    dragging = true
    startY = lastY = e.clientY
    lastT = performance.now()
    vy = 0
    currentDy = baseOffset
    setDragY(currentDy)
    d.setPointerCapture(e.pointerId)
  })
  d.addEventListener('pointermove', e => {
    if (!dragging) return
    const now = performance.now(), dt = Math.max(1, now - lastT)
    vy = ((e.clientY - lastY) / dt) * 1000
    lastY = e.clientY
    lastT = now
    const raw = baseOffset + (e.clientY - startY)
    currentDy = raw < 0 ? -Math.pow(-raw, 0.72) * 1.5 : raw
    setDragY(currentDy)
  })
  const onUp = () => {
    if (!dragging) return
    dragging = false
    const h = d.getBoundingClientRect().height || 320
    const projected = currentDy + Math.max(-220, Math.min(480, (vy / 1000) * 0.992 / (1 - 0.992)))
    if (projected > h * 0.36 || currentDy > h * 0.42) {
      if (calm.matches) { dragAnim?.cancel(); closeSheet(); return }
      d.style.pointerEvents = 'none'
      const out = d.animate([{ transform: `translateY(${currentDy}px)`, opacity: 1 }, { transform: `translateY(${h + 24}px)`, opacity: 0.6 }], { duration: 220, easing: 'cubic-bezier(0.32, 0, 0.67, 0)', fill: 'forwards' })
      out.finished.then(() => { out.cancel(); dragAnim?.cancel(); d.style.pointerEvents = ''; closeSheet() }, () => { d.style.pointerEvents = '' })
    } else {
      const back = d.animate([{ transform: `translateY(${currentDy}px)` }, { transform: 'translateY(0px)' }], { duration: calm.matches ? 100 : 340, easing: 'cubic-bezier(0.2, 0.9, 0.25, 1.02)' })
      back.finished.then(() => { dragAnim?.cancel(); dragAnim = null }, () => {})
    }
  }
  d.addEventListener('pointerup', onUp)
  d.addEventListener('pointercancel', onUp)
}

// 1:1 left-edge swipe back on phone sub-panes.
export function setupEdgeSwipe(panes, onBack) {
  const skipTarget = 'button, a, input, textarea, select, label, summary, .code-pre, .table-wrap, .wide-one, .diff-slab, .cmd-slab, .math-inline.is-wide, .board'
  panes.forEach(pane => {
    let armed = false, swiping = false, pointerId = -1, startX = 0, startY = 0, baseDx = 0, lastX = 0, lastT = 0, vx = 0, dx = 0, swipeAnim = null
    pane.addEventListener('pointerdown', e => {
      if (e.pointerType !== 'touch' || wide.matches || $('#app').dataset.view === 'list') return
      if (e.target instanceof Element && e.target.closest(skipTarget)) return
      const rect = pane.getBoundingClientRect()
      if (e.clientX - rect.left > 28) return
      armed = true
      swiping = false
      pointerId = e.pointerId
      startX = lastX = e.clientX
      startY = e.clientY
      lastT = performance.now()
      vx = 0
      dx = 0
    })
    pane.addEventListener('pointermove', e => {
      if (!armed || e.pointerId !== pointerId) return
      if (!swiping) {
        const moveX = e.clientX - startX, moveY = e.clientY - startY
        if (Math.abs(moveY) > 10 && Math.abs(moveY) >= Math.abs(moveX)) {
          armed = false
          return
        }
        if (moveX <= 10 || Math.abs(moveX) <= Math.abs(moveY) * 1.5) return
        const m = new DOMMatrixReadOnly(getComputedStyle(pane).transform)
        baseDx = Math.max(0, m.m41 || 0)
        pane.getAnimations().forEach(a => a.cancel())
        swipeAnim = null
        swiping = true
        startX = lastX = e.clientX
        lastT = performance.now()
        try { pane.setPointerCapture(e.pointerId) } catch {}
      }
      const now = performance.now(), dt = Math.max(1, now - lastT)
      vx = ((e.clientX - lastX) / dt) * 1000
      lastX = e.clientX
      lastT = now
      dx = Math.max(0, baseDx + (e.clientX - startX))
      swipeAnim?.cancel()
      swipeAnim = pane.animate([{ transform: `translateX(${dx}px)` }, { transform: `translateX(${dx}px)` }], { duration: 1, fill: 'forwards' })
    })
    const finish = e => {
      if (!armed || e.pointerId !== pointerId) return
      const wasSwiping = swiping
      armed = false
      swiping = false
      pointerId = -1
      if (!wasSwiping) return
      const w = pane.getBoundingClientRect().width || 428
      if (e.type !== 'pointercancel' && (dx > w * 0.34 || vx > 650)) {
        if (calm.matches) {
          swipeAnim?.cancel()
          swipeAnim = null
          onBack()
          return
        }
        const out = pane.animate([{ transform: `translateX(${dx}px)` }, { transform: `translateX(${w}px)` }], { duration: 220, easing: 'cubic-bezier(0.22, 1, 0.36, 1)' })
        out.finished.then(() => { swipeAnim?.cancel(); swipeAnim = null; onBack() }, () => {})
      } else {
        if (calm.matches) {
          swipeAnim?.cancel()
          swipeAnim = null
          return
        }
        const snap = pane.animate([{ transform: `translateX(${dx}px)` }, { transform: 'translateX(0px)' }], { duration: 280, easing: 'cubic-bezier(0.22, 1, 0.36, 1)' })
        snap.finished.then(() => { swipeAnim?.cancel(); swipeAnim = null }, () => {})
      }
    }
    pane.addEventListener('pointerup', finish)
    pane.addEventListener('pointercancel', finish)
  })
}

export const settle = 700 // milliseconds in which a tap cannot have been meant for what has just come

export function sure(title, text, yes, act) {
  const wrong = el('p', { class: 'err', role: 'alert' })
  const opened = Date.now()
  let busy = false
  const yesBtn = el('button', { type: 'button', class: 'btn btn-danger', text: yes, onclick: async () => {
    if (busy || Date.now() - opened < settle) return
    busy = true
    yesBtn.disabled = true
    wrong.textContent = ''
    try {
      await act()
      if (d.open) d.close()
    } catch (problem) {
      wrong.textContent = problem.message
    } finally {
      busy = false
      yesBtn.disabled = false
    }
  } })
  const d = sheet(title, el('p', { class: 'sheet-sub', text }), wrong, el('div', { class: 'action-pair', 'data-equal': 'true' },
    el('button', { type: 'button', class: 'btn btn-quiet', text: 'Cancel', autofocus: true, onclick: () => d.close() }),
    yesBtn))
  settleSheet()
}

export const agree = ({ title, asks, notes }) => new Promise(done => {
  const opened = Date.now()
  let settled = false
  const finish = yes => {
    if (settled) return
    settled = true
    done(yes)
  }
  const d = sheet(title, el('p', {}, el('b', { text: asks })), ...(notes || []).map(text => el('p', { class: 'sheet-sub', text })),
    el('div', { class: 'action-pair', 'data-equal': 'true' },
      el('button', { type: 'button', class: 'btn btn-quiet', text: 'No', autofocus: true, onclick: () => d.close() }),
      el('button', { type: 'button', class: 'btn btn-primary', text: 'Yes', onclick: () => {
        if (Date.now() - opened < settle) return
        finish(true)
        d.close()
      } })))
  settleSheet()
  const over = () => {
    if (d.open) return
    d.removeEventListener('close', over)
    finish(false)
  }
  d.addEventListener('close', over)
})

let shown = null, ofChat = false

export function tip(content, chat = false) {
  endTip()
  shown = el('div', { class: 'tip', role: 'status' }, ...content)
  ofChat = chat
  placeTip()
  return shown
}

export function endTip() {
  shown?.remove()
  shown = null
}

export function renderFileChips(container, list, onRemove) {
  container?.replaceChildren(...list.map((f, i) => el('span', { class: 'file file-chip' },
    f.data ? el('img', { src: 'data:image/*;base64,' + f.data, alt: '' }) : icon('file', 'ic-xs'),
    el('span', { class: 'cut', text: f.name }),
    el('button', { type: 'button', class: 'file-chip-rm', 'aria-label': 'Take ' + f.name + ' away', onclick: () => onRemove(i) }, icon('close', 'ic-xs')))))
}

export function placeTip() {
  if (!shown) return
  const view = $('#app').dataset.view
  if (ofChat && view !== 'chat') return endTip()
  const slot = ofChat ? '#tip-chat'
    : view === 'team' ? '#tip-team'
    : view === 'recap' ? '#tip-recap'
    : view === 'chat' && !wide.matches ? '#tip-chat'
    : '#tip'
  $(slot)?.append(shown)
}

export function briefly(text, chat = $('#app')?.dataset.view === 'chat') {
  const mine = tip([el('b', { text })], chat)
  setTimeout(() => { if (mine === shown) endTip() }, 5000)
  return mine
}

// copies is a visible text + icon copy button that turns into "Copied" for 1.5s.
export const copies = (name, text, { label = 'Copy', flush = false } = {}) => {
  let timer = 0
  const b = el('button', {
    type: 'button',
    class: flush ? 'flush-action copy' : 'copy-btn copy',
    'aria-label': name,
    title: name,
    onclick: async () => {
      const ok = isSecureContext && navigator.clipboard ? await navigator.clipboard.writeText(text()).then(() => true, () => false) : copyOld(text())
      if (!ok) return briefly('The browser did not let kode copy this. Hold the text to select it.')
      clearTimeout(timer)
      b.replaceChildren(icon('check', 'ic-xs'), el('span', { text: 'Copied' }))
      b.setAttribute('aria-label', 'Copied')
      timer = setTimeout(() => {
        b.replaceChildren(icon('copy', 'ic-xs'), el('span', { text: label }))
        b.setAttribute('aria-label', name)
      }, 1500)
    },
  }, icon('copy', 'ic-xs'), el('span', { text: label }))
  return b
}

function copyOld(text) {
  const from = document.activeElement, field = el('textarea', { class: 'unseen', readonly: true, value: text })
  document.body.append(field)
  field.select()
  field.setSelectionRange(0, text.length)
  const ok = document.execCommand('copy')
  field.remove()
  from?.focus()
  return ok
}

export function ago(when, now = Date.now()) {
  const at = new Date(when), minutes = Math.floor((now - at) / 60000)
  if (minutes < 1) return 'now'
  if (minutes < 60) return minutes + 'm'
  const day = new Date(now)
  if (at.toDateString() === day.toDateString()) return at.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false })
  if (now - at < 6 * 864e5) return at.toLocaleDateString([], { weekday: 'short' })
  return at.toLocaleDateString([], { day: 'numeric', month: 'short' })
}
