// Charts as SVG, in the colors that the terminal gives them.
import { el, svg } from './ui.js'

const colors = ['#4a9eec', '#f09e42', '#46c486', '#e26cb8', '#967cf6', '#d0b454']
const large = new Intl.NumberFormat('en', { notation: 'compact', maximumSignificantDigits: 4 }) // 122.5K, where an exponent would hide the difference
const number = v => Math.abs(v) >= 1e5 ? large.format(v) : v !== 0 && Math.abs(v) < 1e-3 ? v.toExponential(1) : String(+v.toPrecision(4))
const text = (words, props) => {
  const e = svg('text', props)
  e.textContent = words
  return e
}

export function legend(names) {
  if (!names?.length) return null
  return el('p', { class: 'legend' }, names.map(n => {
    const dot = svg('svg', { viewBox: '0 0 10 10', 'aria-hidden': 'true' }, svg('circle', { cx: 5, cy: 5, r: 5, fill: colors[n.color % colors.length] }))
    return el('span', {}, dot, n.name)
  }))
}

const W = 340, left = 44, right = 8
const short = name => name.length > 46 ? name.slice(0, 45) + '…' : name // what has room beside an axis

// frame is a plot with its y axis and the names of both, high units from top to bottom. The
// axes have their numbers at the places where the terminal has them.
function frame(c, says, high = 168) {
  const top = c.y ? 24 : 12, bottom = top + high
  const y = v => top + (c.high - v) / (c.high - c.low || 1) * high
  const e = svg('svg', { class: 'plot', viewBox: `0 0 ${W} ${bottom + (c.x ? 46 : 30)}`, role: 'img', 'aria-label': says })
  for (const v of c.up || []) {
    e.append(svg('path', { class: 'grid', d: `M${left} ${y(v)}H${W - right}` }), text(number(v), { x: left - 6, y: y(v) + 4, 'text-anchor': 'end' }))
  }
  if (c.y) e.append(text(short(c.y), { x: left, y: 10 }))
  if (c.x) e.append(text(short(c.x), { x: (left + W - right) / 2, y: bottom + 40, 'text-anchor': 'middle' }))
  return { e, y, top, below: bottom + 18 }
}

const says = c => `A chart of ${(c.series || []).join(', ') || c.y || 'values'}${c.x ? ' by ' + c.x : ''}: ` + c.values.map(row => row.map((v, i) => `${c.labels?.[i] ?? i + 1} ${v === null ? 'nothing' : number(v)}`).slice(0, 40).join(', ')).join('; ')

function rows(c) { // bars from left to right, for many of them or long names
  const high = Math.max(0, ...c.values.flat().map(v => v ?? 0)), low = Math.min(0, ...c.values.flat().map(v => v ?? 0)), each = 14 * c.values.length + 24
  const x = v => (v - low) / (high - low || 1) * (W - 60)
  const names = [c.x, c.y].filter(Boolean).join(' · '), top = names ? 22 : 0
  const e = svg('svg', { class: 'plot', viewBox: `0 0 ${W} ${top + each * c.labels.length}`, role: 'img', 'aria-label': says(c) })
  if (names) e.append(text(short(names), { x: 0, y: 10 }))
  c.labels.forEach((label, i) => {
    e.append(text(label, { x: 0, y: top + i * each + 13 }))
    c.values.forEach((row, k) => {
      if (row[i] === null || row[i] === undefined) return
      const at = top + i * each + 18 + k * 14
      e.append(svg('rect', { x: Math.min(x(0), x(row[i])), y: at, width: Math.max(1, Math.abs(x(row[i]) - x(0))), height: 11, rx: 3, fill: colors[k % colors.length] }), text(number(row[i]), { x: Math.max(x(0), x(row[i])) + 6, y: at + 10 }))
    })
  })
  return e
}

function bars(c) {
  const labels = c.labels || []
  if (labels.length > 8 || labels.some(l => l.length * 7 > (W - left) / labels.length)) return rows(c)
  const { e, y, below } = frame(c, says(c))
  const each = (W - left - right) / labels.length, wide = Math.min(34, each * .74 / c.values.length)
  labels.forEach((label, i) => {
    const middle = left + each * (i + .5)
    e.append(text(label, { x: middle, y: below, 'text-anchor': 'middle' }))
    c.values.forEach((row, k) => {
      if (row[i] === null || row[i] === undefined) return
      const x = middle + (k - c.values.length / 2) * wide
      e.append(svg('rect', { x: x + 1, y: Math.min(y(0), y(row[i])), width: wide - 2, height: Math.max(1, Math.abs(y(row[i]) - y(0))), rx: 3, fill: colors[k % colors.length] }))
      if (c.values.length === 1) e.append(text(number(row[i]), { x: middle, y: Math.min(y(0), y(row[i])) - 4, 'text-anchor': 'middle' }))
    })
  })
  return e
}

function lines(c) {
  const { e, y, below } = frame(c, says(c))
  const n = Math.max(...c.values.map(row => row.length)), x = i => left + (n < 2 ? .5 : i / (n - 1)) * (W - left - right)
  const names = c.labels || [], every = Math.ceil(names.length / 6)
  names.forEach((name, i) => {
    if (i % every === 0) e.append(text(name, { x: x(i), y: below, 'text-anchor': i === 0 && names.length > 1 ? 'start' : i === names.length - 1 && names.length > 1 ? 'end' : 'middle' }))
  })
  c.values.forEach((row, k) => {
    let d = ''
    row.forEach((v, i) => { if (v !== null) d += `${i && row[i - 1] !== null ? 'L' : 'M'}${x(i).toFixed(1)} ${y(v).toFixed(1)}` })
    e.append(svg('path', { d, fill: 'none', stroke: colors[k % colors.length], 'stroke-width': 2, 'stroke-linejoin': 'round' }))
    if (row.length <= 24) row.forEach((v, i) => { if (v !== null) e.append(svg('circle', { cx: x(i), cy: y(v), r: 3, fill: colors[k % colors.length] })) })
  })
  return e
}

function cells(c) {
  const all = c.values.flat().filter(v => v !== null), low = Math.min(...all), high = Math.max(...all)
  return el('div', { class: 'wide-one', tabindex: 0 }, el('table', { class: 'cells' }, el('thead', {}, el('tr', {}, el('td', { text: (c.y || '') + (c.x ? ' \\ ' + c.x : '') }), (c.series || []).map(s => el('th', { text: s })))),
    el('tbody', {}, (c.labels || []).map((label, i) => el('tr', {}, el('th', { text: label }), c.values.map(row => {
      const v = row[i], cell = el('td', { text: v === null || v === undefined ? '' : number(v) })
      if (v !== null && v !== undefined) cell.style.setProperty('--part', Math.round((v - low) / (high - low || 1) * 100) + '%')
      return cell
    }))))))
}

// plane is a picture of points, functions or a map, with its axes around it. It has the form of
// the one in the terminal, so that a circle is round.
function plane(c, picture, says) {
  const wide = W - left - right, high = wide * 9 / 16
  const { e, top, below } = frame(c, says, high)
  e.append(svg('rect', { x: left, y: top, width: wide, height: high, fill: '#14181b' }))
  if (isPicture(picture)) e.append(svg('image', { href: picture, x: left, y: top, width: wide, height: high, preserveAspectRatio: 'none' }))
  for (const v of c.across || []) {
    const name = number(v)
    e.append(text(name, { x: Math.min(left + (v - c.ends[0]) / (c.ends[1] - c.ends[0]) * wide, W - name.length * 3.5), y: below, 'text-anchor': 'middle' }))
  }
  return e
}

export const isPicture = url => /^data:image\/png;base64,[A-Za-z0-9+/=]+$/.test(url || '')

export const chart = (c, picture, says) => ({ bars, cells, plane }[c.form] || lines)(c, picture, says)
