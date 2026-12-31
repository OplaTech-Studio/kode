// Charts as SVG, in the colors that the terminal gives them.
import { el, svg } from './ui.js'

const colors = ['#4a9eec', '#f09e42', '#46c486', '#e26cb8', '#967cf6', '#d0b454']
const number = v => Math.abs(v) >= 1e5 || v !== 0 && Math.abs(v) < 1e-3 ? v.toExponential(1) : String(+v.toPrecision(4))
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

// nice are round numbers from low to high.
function nice(low, high) {
  const span = high - low || 1, step = 10 ** Math.floor(Math.log10(span / 3)), by = [1, 2, 5, 10].map(k => k * step).find(k => span / k <= 4.5) || span
  const out = []
  for (let v = Math.ceil(low / by - 1e-9) * by; v <= high + by * 1e-9 && out.length < 12; v += by) out.push(+v.toPrecision(12))
  return out
}

const W = 340, H = 210, left = 44, right = 8, top = 12, bottom = 30

function frame(c, low, high, says) {
  const y = v => top + (high - v) / (high - low || 1) * (H - top - bottom)
  const e = svg('svg', { class: 'plot', viewBox: `0 0 ${W} ${H + (c.x ? 16 : 0)}`, role: 'img', 'aria-label': says })
  for (const v of nice(low, high)) {
    e.append(svg('path', { class: 'grid', d: `M${left} ${y(v)}H${W - right}` }), text(number(v), { x: left - 6, y: y(v) + 4, 'text-anchor': 'end' }))
  }
  if (c.y) e.append(text(c.y, { x: left, y: 9 }))
  if (c.x) e.append(text(c.x, { x: (left + W - right) / 2, y: H + 12, 'text-anchor': 'middle' }))
  return { e, y }
}

const says = c => `A chart of ${(c.series || []).join(', ') || c.y || 'values'}: ` + c.values.map(row => row.map((v, i) => `${c.labels?.[i] ?? i + 1} ${v === null ? 'nothing' : number(v)}`).slice(0, 40).join(', ')).join('; ')

function rows(c) { // bars from left to right, for many of them or long names
  const high = Math.max(0, ...c.values.flat().map(v => v ?? 0)), low = Math.min(0, ...c.values.flat().map(v => v ?? 0)), each = 14 * c.values.length + 24
  const x = v => (v - low) / (high - low || 1) * (W - 60)
  const e = svg('svg', { class: 'plot', viewBox: `0 0 ${W} ${each * c.labels.length}`, role: 'img', 'aria-label': says(c) })
  c.labels.forEach((label, i) => {
    e.append(text(label, { x: 0, y: i * each + 13 }))
    c.values.forEach((row, k) => {
      if (row[i] === null || row[i] === undefined) return
      const at = i * each + 18 + k * 14
      e.append(svg('rect', { x: Math.min(x(0), x(row[i])), y: at, width: Math.max(1, Math.abs(x(row[i]) - x(0))), height: 11, rx: 3, fill: colors[k % colors.length] }), text(number(row[i]), { x: Math.max(x(0), x(row[i])) + 6, y: at + 10 }))
    })
  })
  return e
}

function bars(c) {
  const labels = c.labels || []
  if (labels.length > 8 || labels.some(l => l.length * 7 > (W - left) / labels.length)) return rows(c)
  const all = c.values.flat().map(v => v ?? 0), low = Math.min(0, ...all), high = Math.max(0, ...all)
  const { e, y } = frame(c, low, high, says(c))
  const each = (W - left - right) / labels.length, wide = Math.min(34, each * .74 / c.values.length)
  labels.forEach((label, i) => {
    const middle = left + each * (i + .5)
    e.append(text(label, { x: middle, y: H - bottom + 18, 'text-anchor': 'middle' }))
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
  const { e, y } = frame(c, c.low, c.high, says(c))
  const n = Math.max(...c.values.map(row => row.length)), x = i => left + (n < 2 ? .5 : i / (n - 1)) * (W - left - right)
  const names = c.ends?.length ? c.ends.map((v, i) => [number(v), i / (c.ends.length - 1 || 1) * (n - 1)]) : (c.labels || []).map((l, i) => [l, i])
  const every = Math.ceil(names.length / 6)
  names.forEach(([name, i], k) => {
    if (k % every === 0) e.append(text(name, { x: x(i), y: H - bottom + 18, 'text-anchor': k === 0 && names.length > 1 ? 'start' : k === names.length - 1 && names.length > 1 ? 'end' : 'middle' }))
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
  return el('div', { class: 'wide-one', tabindex: 0 }, el('table', { class: 'cells' }, el('thead', {}, el('tr', {}, el('td'), (c.series || []).map(s => el('th', { text: s })))),
    el('tbody', {}, (c.labels || []).map((label, i) => el('tr', {}, el('th', { text: label }), c.values.map(row => {
      const v = row[i], cell = el('td', { text: v === null || v === undefined ? '' : number(v) })
      if (v !== null && v !== undefined) cell.style.setProperty('--part', Math.round((v - low) / (high - low || 1) * 100) + '%')
      return cell
    }))))))
}

export const chart = c => ({ bars, cells }[c.form] || lines)(c)
