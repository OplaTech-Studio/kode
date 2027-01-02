// Makes elements of the blocks that kode has made of an answer. What a model wrote arrives as
// text and numbers, and goes into the page as text and numbers.
import { copies, el, svg } from './ui.js'
import { chart, isPicture, legend } from './chart.js'

const mathSpace = 'http://www.w3.org/1998/Math/MathML'
const mathTags = new Set(['mrow', 'mi', 'mn', 'mo', 'mtext', 'mfrac', 'msqrt', 'mroot', 'msub', 'msup', 'msubsup', 'munder', 'mover', 'munderover', 'mtable', 'mtr', 'mtd'])

function formula(tree) {
  if (typeof tree === 'string') return document.createTextNode(tree)
  const [tag, ...inside] = tree
  const e = document.createElementNS(mathSpace, mathTags.has(tag) ? tag : 'mrow')
  for (const part of inside) {
    if (Array.isArray(part) || typeof part === 'string') e.append(formula(part))
    else if (part.accent) e.setAttribute('accent', 'true')
  }
  return e
}

const inlineMathBox = (wrap, cell) => cell
  ? (cell.closest('.table-wrap, .wide-one, .it') || cell)
  : (wrap.closest('li, blockquote, p, figcaption, h1, h2, h3, h4, h5, h6, .it') || wrap.parentElement)

const inlineMathMap = new WeakMap()
const inlineMathRO = new ResizeObserver(entries => {
  for (const entry of entries) {
    const items = inlineMathMap.get(entry.target)
    if (items) for (const item of items) syncInlineMath(item)
  }
})

function syncInlineMath({ wrap, math, cell }) {
  if (!wrap.isConnected) return
  const box = inlineMathBox(wrap, cell)
  if (!box) return
  const cs = getComputedStyle(box)
  let avail = box.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight)
  if (cell) {
    const rem = parseFloat(getComputedStyle(document.documentElement).fontSize) || 16
    avail = Math.min(avail - 24, Math.max(12 * rem, avail - 72), 26 * rem)
  }
  if (avail <= 0) return
  const mathW = Math.max(math.scrollWidth, math.getBoundingClientRect().width)
  const wide = mathW > avail + 1
  wrap.classList.toggle('is-wide', wide)
  if (wide) {
    wrap.tabIndex = 0
    wrap.classList.toggle('goes-left', wrap.scrollLeft > 1)
    wrap.classList.toggle('goes-right', wrap.scrollWidth - wrap.clientWidth - wrap.scrollLeft > 1)
  } else {
    wrap.removeAttribute('tabindex')
    wrap.classList.remove('goes-left', 'goes-right')
  }
}

// inlineMath wraps inline <math> so short formulas keep native inline height and baseline while
// wide formulas get their own horizontal scroller in both WebKit and Chromium.
function inlineMath(math) {
  const wrap = el('span', { class: 'math-inline' }, math)
  wrap.addEventListener('scroll', () => {
    if (!wrap.classList.contains('is-wide')) return
    wrap.classList.toggle('goes-left', wrap.scrollLeft > 1)
    wrap.classList.toggle('goes-right', wrap.scrollWidth - wrap.clientWidth - wrap.scrollLeft > 1)
  }, { passive: true })
  const attach = () => {
    const cell = wrap.closest('td, th')
    const box = inlineMathBox(wrap, cell)
    if (!box) return false
    const item = { wrap, math, cell }
    let set = inlineMathMap.get(box)
    if (!set) {
      set = new Set()
      inlineMathMap.set(box, set)
      inlineMathRO.observe(box)
    }
    set.add(item)
    if (wrap.isConnected) syncInlineMath(item)
    return true
  }
  queueMicrotask(() => { if (!attach()) requestAnimationFrame(attach) })
  return wrap
}

function maths(tree, says, block) {
  const e = document.createElementNS(mathSpace, 'math')
  if (block) e.setAttribute('display', 'block')
  e.setAttribute('aria-label', says)
  e.append(formula(tree))
  return block ? e : inlineMath(e)
}

const styles = [['b', 'strong'], ['i', 'em'], ['x', 's'], ['c', 'code'], ['d', 'small']]

export function span(s) {
  if (s.m) return maths(s.m, s.t, false)
  const style = s.y || ''
  let e = document.createTextNode(s.t)
  const colour = { k: 'hl-key', s: 'hl-text', n: 'hl-number' }[/[ksn]/.exec(style)?.[0]]
  if (colour) e = el('span', { class: colour }, e)
  for (const [letter, tag] of styles) if (style.includes(letter)) e = el(tag, {}, e)
  if (s.a && /^(?:https?:\/\/|mailto:[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+$)/i.test(s.a)) e = el('a', { href: s.a, target: '_blank', rel: 'noopener noreferrer' }, e)
  return e
}
const spans = list => (list || []).map(span)

// list makes nested lists of items with levels.
function list(items) {
  const top = el('div', { class: 'lists' })
  const open = []
  for (const item of items) {
    const level = item.n || 0, tag = item.mark ? 'ol' : 'ul'
    while (open.length && (open.at(-1).level > level || open.at(-1).level === level && open.at(-1).tag !== tag)) open.pop()
    if (!open.length || open.at(-1).level < level) {
      const e = el(tag, item.mark ? { start: parseInt(item.mark, 10) || 1 } : {})
      ;(open.at(-1)?.e.lastElementChild || top).append(e)
      open.push({ level, tag, e })
    }
    open.at(-1).e.append(el('li', {}, spans(item.s)))
  }
  return top.childElementCount === 1 ? top.firstElementChild : top
}

function drawing(d, says) {
  const w = 8.4, h = 18, e = svg('svg', { class: 'drawing', viewBox: `0 0 ${d.w * w} ${d.h * h}`, width: d.w * w, height: d.h * h, role: 'img', 'aria-label': says })
  e.append(svg('path', { class: 'lines', d: d.lines.map(([a, b, c, f]) => `M${a * w / 2} ${b * h / 2}L${c * w / 2} ${f * h / 2}`).join('') }))
  for (const [x, y, way] of d.arrows) {
    const [dx, dy] = [[0, 1], [-1, 0], [0, -1], [1, 0]][way]
    e.append(svg('path', { class: 'lines', d: `M${(x + .5 + dx / 2) * w} ${(y + .5 + dy / 2) * h}L${(x + .5) * w} ${(y + .5) * h}` }), svg('path', { class: 'arrow', d: 'M-4 3L0 -4L4 3Z', transform: `translate(${(x + .5) * w} ${(y + .5) * h}) rotate(${way * 90})` }))
  }
  for (const t of d.texts) {
    const text = svg('text', { x: t.x * w, y: (t.y + .72) * h, textLength: [...t.t].length * w, lengthAdjust: 'spacingAndGlyphs' })
    text.textContent = t.t
    e.append(text)
  }
  return fades(el('div', { class: 'wide-one', tabindex: 0 }, e))
}

// fades has an edge of e fade behind which it goes on to the side.
function fades(e) {
  const look = () => {
    e.classList.toggle('goes-left', e.scrollLeft > 1)
    e.classList.toggle('goes-right', e.scrollWidth - e.clientWidth - e.scrollLeft > 1)
  }
  e.addEventListener('scroll', look, { passive: true })
  new ResizeObserver(look).observe(e)
  return e
}

// diff is a change line by line, with the numbers that the lines have in the file.
export const diff = lines => {
  const maxLn = lines.reduce((m, l) => l.n > m ? l.n : m, 0)
  const slab = el('div', { class: 'diff-slab', tabindex: 0 },
    el('div', { class: 'diff-lines' },
      lines.map(l => el('div', { class: 'diff-line' + (l.k === 'a' ? ' is-add' : l.k === 'd' ? ' is-del' : l.k === 'm' ? ' is-meta' : '') },
        el('span', { class: 'diff-ln num', text: l.n ? String(l.n) : '' }),
        el('span', { class: 'diff-sig', text: l.k === 'a' ? '+' : l.k === 'd' ? '-' : ' ' }),
        el('span', { class: 'diff-code', text: l.t })))))
  slab.style.setProperty('--ln-ch', String(Math.max(3, String(maxLn || 1).length)))
  return fades(slab)
}

// changed counts the lines of a change.
export const changed = lines => lines.length > 0 && el('span', { class: 'diff-stat num' },
  el('span', { class: 'stat-add', text: '+' + lines.filter(l => l.k === 'a').length }),
  el('span', { class: 'stat-del', text: '-' + lines.filter(l => l.k === 'd').length }))

// codeBand renders a Direction A frameless full-width code band with a clear Copy button.
export function codeBand(b) {
  const pre = fades(el('pre', { class: 'code-pre', tabindex: 0 },
    el('code', {}, (b.lines || []).flatMap((line, i) => [i ? '\n' : null, ...spans(line)]))))
  return el('div', { class: 'code-band' },
    el('div', { class: 'code-head' },
      el('span', { class: 'code-file cut', text: b.says || b.lang || 'code' }),
      copies('Copy the code', () => code(b), { label: 'Copy', flush: false })),
    pre)
}

const makers = {
  diff: b => diff(b.diff || []),
  p: b => el('p', {}, spans(b.s)),
  h: b => el('h' + Math.min(6, (b.n || 1) + 1), {}, spans(b.s)),
  quote: b => el('blockquote', {}, b.blocks ? el('div', { class: 'it' }, b.blocks.map(block)) : spans(b.s)),
  list: b => list(b.items || []),
  rule: () => el('hr'),
  code: b => codeBand(b),
  math: b => fades(el('div', { class: 'wide-one', tabindex: 0 }, maths(b.m, b.says, true))),
  table: b => {
    const [head = [], ...rows] = b.rows, side = i => b.sides?.[i] ? { class: 'to-' + b.sides[i] } : {}
    const heads = head.map((c, i) => {
      const e = el('th', side(i), spans(c)), texts = b.rows.map(row => (row[i] || []).map(s => s.t).join(''))
      const most = Math.max(...texts.flatMap(t => head.length > 4 ? t.length : t.split(/\s+/).map(word => word.length)))
      e.style.minWidth = `calc(${Math.min(most, 12)}ch + 24px)`
      return e
    })
    return fades(el('div', { class: 'wide-one table-wrap', tabindex: 0 }, el('table', { class: 'clean-table' }, el('thead', {}, el('tr', {}, heads)),
      el('tbody', {}, rows.map(row => el('tr', {}, row.map((c, i) => el('td', side(i), spans(c)))))))))
  },
  chart: b => {
    const plot = chart(b.chart, b.picture, b.says)
    if (plot?.classList?.contains('wide-one')) fades(plot)
    return el('figure', {}, b.s && el('figcaption', {}, spans(b.s)), plot, legend(b.legend), b.chart.scale && el('p', { class: 'foot', text: b.chart.scale }))
  },
  picture: b => el('figure', {}, b.s && el('figcaption', {}, spans(b.s)), isPicture(b.picture) && el('img', { src: b.picture, alt: b.says || 'A picture' }), legend(b.legend), b.says && el('p', { class: 'foot', text: b.says })),
  drawing: b => drawing(b.drawing, b.says),
  wait: () => el('p', { class: 'foot', text: 'Drawing…' }),
}

export const code = b => (b.lines || []).map(line => line.map(s => s.t).join('')).join('\n')

const marks = [['c', '`'], ['x', '~~'], ['i', '*'], ['b', '**']]
const written = list => (list || []).map(s => {
  let t = s.t
  if (s.m) return t
  const [, before, inside, after] = /^(\s*)([^]*?)(\s*)$/.exec(t)
  if (!inside) return t
  t = inside
  for (const [letter, mark] of marks) if ((s.y || '').includes(letter)) t = mark + t + mark
  return before + (s.a && s.a !== s.t ? `[${t}](${s.a})` : t) + after
}).join('')

const quoted = text => text.split('\n').map(l => l ? '> ' + l : '>').join('\n')

const writers = {
  h: b => '#'.repeat(b.n || 1) + ' ' + written(b.s),
  quote: b => quoted(b.blocks ? markdown(b.blocks) : written(b.s)),
  list: b => (b.items || []).map(i => '  '.repeat(i.n || 0) + (i.mark || '-') + ' ' + written(i.s)).join('\n'),
  rule: () => '---',
  code: b => {
    const text = code(b), fence = '`'.repeat(Math.max(3, ...(text.match(/`{3,}/g) || []).map(ticks => ticks.length + 1)))
    return `${fence}${b.lang || ''}\n${text}\n${fence}`
  },
  table: b => b.rows.map(row => '| ' + row.map(cell => written(cell).replaceAll('|', '\\|')).join(' | ') + ' |').toSpliced(1, 0, '|' + ' --- |'.repeat(b.rows[0].length)).join('\n'),
}

export const markdown = blocks => blocks.map(b => (writers[b.k] || (b => b.says || written(b.s)))(b)).filter(Boolean).join('\n\n')

export const block = b => (makers[b.k] || makers.p)(b)
