// Mode and Model choosers: anchored light popovers on wide screens (< 150ms),
// native bottom sheets on phones, sharing one keyboard and accessible grammar.
import { $, closeSheet, el, icon, mouse, onSheetClose, sheet, shortModelName, tall, wide } from './ui.js'
import { wasKeyboardOpenFor } from './keyboard.js'

export const MODE_SPECS = [
  { id: 'default', label: 'Ask first', desc: 'Asks before it edits files or runs commands.', wideFreedom: false },
  { id: 'acceptEdits', label: 'Accept edits', desc: 'Edits files by itself; asks before commands.', wideFreedom: false },
  { id: 'plan', label: 'Plan', desc: 'Reads and plans; changes nothing.', wideFreedom: false },
  { id: 'auto', label: 'Auto', desc: 'Goes on alone; a second model judges what is risky.', wideFreedom: true },
]

export function modeLabel(id) {
  return MODE_SPECS.find(m => m.id === id)?.label || (id === 'bypassPermissions' ? 'Bypass' : id || 'Ask first')
}

function loadRecentModels() {
  try {
    const raw = JSON.parse(localStorage.getItem('recent:models') || '[]')
    return Array.isArray(raw) ? raw.filter(x => typeof x === 'string') : []
  } catch {
    return []
  }
}

export function rememberModel(prev, next) {
  if (!prev || prev === next) return
  const list = [prev, ...loadRecentModels().filter(m => m !== prev && m !== next)].slice(0, 3)
  localStorage.setItem('recent:models', JSON.stringify(list))
}

function parseModelOffer(m) {
  const id = m.name || ''
  const slash = id.indexOf('/')
  const short = shortModelName(id)
  const provider = m.provider || (slash > 0 ? id.slice(0, slash) : '')
  const aliasOf = m.aliasOf || ''
  const vision = !!m.vision
  let context = '', price = ''
  const extra = []
  for (const part of (m.does || '').split(' · ').map(s => s.trim()).filter(Boolean)) {
    if (/context/i.test(part)) context = part
    else if (part.startsWith('$')) price = part.replace(/\s*per 1M\b/i, '').replace('/', ' / ')
    else extra.push(part)
  }
  return { id, short, provider, aliasOf, vision, context, price, extra, does: m.does || '' }
}

const popMode = () => $('#pop-mode')
const popModel = () => $('#pop-model')
let openSheetKind = '' // 'mode' | 'model' | ''
let savedSel = null

export function isChooserOpen() {
  return !!(openSheetKind || popMode()?.matches(':popover-open') || popModel()?.matches(':popover-open'))
}

function saveCursor() {
  const field = $('#text')
  if (!field) { savedSel = null; return }
  savedSel = {
    start: field.selectionStart ?? field.value.length,
    end: field.selectionEnd ?? field.value.length,
    restore: mouse.matches || wasKeyboardOpenFor(field),
  }
}

function restoreCursor() {
  const sel = savedSel
  if (!sel?.restore) return
  savedSel = null
  const field = $('#text')
  if (!field || !field.isConnected || field.closest('#dock')?.hidden) return
  field.focus({ preventScroll: true })
  const len = field.value.length
  try { field.setSelectionRange(Math.min(sel.start, len), Math.min(sel.end, len)) } catch {}
}

function usePopover(pop) {
  return wide.matches && tall.matches && mouse.matches && typeof pop?.showPopover === 'function'
}

export function closePopovers(returnFocus = false) {
  for (const p of [popMode(), popModel()]) {
    if (p?.matches(':popover-open')) {
      try { p.hidePopover() } catch {}
    }
  }
  $('#btn-mode')?.setAttribute('aria-expanded', 'false')
  $('#btn-model')?.setAttribute('aria-expanded', 'false')
  if (returnFocus) restoreCursor()
}

function positionFallback(pop, trigger) {
  if (CSS.supports('anchor-name', '--a')) return
  const box = $('.composer-box')
  if (!box || !trigger) return
  const br = box.getBoundingClientRect(), tr = trigger.getBoundingClientRect()
  const w = pop.id === 'pop-model' ? 396 : 364
  const left = Math.max(16, Math.min(tr.left, innerWidth - w - 16))
  const bottom = Math.max(16, innerHeight - br.top + 8)
  pop.style.left = left + 'px'
  pop.style.right = 'auto'
  pop.style.top = 'auto'
  pop.style.bottom = bottom + 'px'
}

function buildModePicker(currentMode, isWorking, onPick, onCancel) {
  let activeIdx = Math.max(0, MODE_SPECS.findIndex(m => m.id === currentMode))
  const listbox = el('div', { class: 'picker-list', role: 'listbox', tabindex: '0', 'aria-label': 'Permission mode' })
  const optionEls = MODE_SPECS.map((m, idx) => {
    const selected = currentMode === m.id
    return el('button', {
      type: 'button',
      id: 'mode-opt-' + idx,
      class: 'picker-opt',
      role: 'option',
      tabindex: '-1',
      'data-mode': m.id,
      'aria-selected': String(selected),
      'data-auto': String(m.wideFreedom),
      'data-active': String(idx === activeIdx),
      onpointerenter: () => setActive(idx),
      onclick: () => onPick(m.id),
    },
      el('span', { class: 'picker-opt-main' },
        el('span', { class: 'picker-opt-top' },
          m.wideFreedom && el('span', { class: 'mode-dot', 'aria-hidden': 'true' }),
          el('span', { class: 'picker-opt-name', text: m.label })),
        el('span', { class: 'picker-opt-desc', text: m.desc })),
      selected && el('span', { class: 'picker-check' }, icon('check', 'ic-sm')))
  })

  function setActive(i) {
    activeIdx = (i + MODE_SPECS.length) % MODE_SPECS.length
    optionEls.forEach((o, idx) => o.setAttribute('data-active', String(idx === activeIdx)))
    listbox.setAttribute('aria-activedescendant', optionEls[activeIdx].id)
  }
  listbox.append(...optionEls)
  setActive(activeIdx)

  listbox.addEventListener('keydown', e => {
    if (e.key === 'ArrowDown') { e.preventDefault(); setActive(activeIdx + 1) }
    else if (e.key === 'ArrowUp') { e.preventDefault(); setActive(activeIdx - 1) }
    else if (e.key === 'Home') { e.preventDefault(); setActive(0) }
    else if (e.key === 'End') { e.preventDefault(); setActive(MODE_SPECS.length - 1) }
    else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); onPick(MODE_SPECS[activeIdx].id) }
    else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); onCancel() }
    else if (e.key.length === 1 && !e.metaKey && !e.ctrlKey && !e.altKey) {
      const ch = e.key.toLowerCase()
      const hit = MODE_SPECS.findIndex((m, idx) => idx !== activeIdx && m.label.toLowerCase().startsWith(ch))
      if (hit >= 0) { e.preventDefault(); setActive(hit) }
    }
  })

  const timing = isWorking
    ? 'Takes effect from the next step. Any open question still waits for you.'
    : 'Takes effect right away for this session.'
  const shell = el('div', { class: 'picker-shell' },
    el('div', { class: 'picker-scroll' }, listbox),
    el('p', { class: 'picker-foot', text: timing }))
  return { shell, focusTarget: listbox }
}

function buildModelPicker(currentId, models, isWorking, onPick, onCancel) {
  const catalog = (models || []).map(parseModelOffer)
  const hasCurrent = !currentId || catalog.some(m => m.id === currentId)
  const all = hasCurrent ? catalog : [parseModelOffer({ name: currentId }), ...catalog]
  const showSearch = all.length > 8
  const hasPrices = all.some(m => m.price)
  const recent = loadRecentModels()

  let query = '', activeIdx = 0, visible = [], optionEls = []

  const searchInput = el('input', {
    type: 'search',
    class: 'picker-search',
    role: 'combobox',
    'aria-expanded': 'true',
    'aria-controls': 'model-listbox',
    'aria-autocomplete': 'list',
    'aria-label': 'Filter models',
    placeholder: 'Filter models…',
  })
  const listbox = el('div', { class: 'picker-list', id: 'model-listbox', role: 'listbox', tabindex: showSearch ? null : '0', 'aria-label': 'Models' })

  function sectionsFor(qStr) {
    const q = qStr.trim().toLowerCase()
    if (q) {
      const hits = all.filter(m => [m.id, m.short, m.aliasOf, m.provider, m.does, m.vision ? 'pictures vision' : ''].join(' ').toLowerCase().includes(q))
      return hits.length ? [{ label: 'Matches', items: hits }] : []
    }
    const used = new Set(), out = []
    const cur = all.find(m => m.id === currentId)
    if (cur) { used.add(cur.id); out.push({ label: 'In use', items: [cur] }) }
    const rec = recent.filter(id => !used.has(id)).map(id => all.find(m => m.id === id)).filter(Boolean)
    if (rec.length) { rec.forEach(m => used.add(m.id)); out.push({ label: 'Recent', items: rec }) }
    const rest = all.filter(m => !used.has(m.id))
    const hasProviders = rest.some(m => m.provider)
    if (hasProviders) {
      const byProv = new Map()
      for (const m of rest) {
        const key = m.provider || 'Other'
        if (!byProv.has(key)) byProv.set(key, [])
        byProv.get(key).push(m)
      }
      for (const [label, items] of byProv) out.push({ label, items, isProvider: true })
    } else if (rest.length) {
      out.push({ label: 'Models', items: rest })
    }
    return out
  }

  function setActive(i) {
    if (!optionEls.length) return
    activeIdx = (i + optionEls.length) % optionEls.length
    optionEls.forEach((o, idx) => o.setAttribute('data-active', String(idx === activeIdx)))
    const cur = optionEls[activeIdx]
    ;(showSearch ? searchInput : listbox).setAttribute('aria-activedescendant', cur.id)
    cur.scrollIntoView({ block: 'nearest' })
  }

  function renderOptions() {
    const sections = sectionsFor(query)
    visible = []
    optionEls = []
    const frag = document.createDocumentFragment()
    if (!sections.length) {
      frag.append(el('p', { class: 'foot', text: 'No matching model in your configuration.' }))
      listbox.replaceChildren(frag)
      return
    }
    sections.forEach(sec => {
      frag.append(el('div', { class: 'picker-group-label', role: 'presentation', text: sec.label }))
      sec.items.forEach(m => {
        const idx = visible.length
        visible.push(m)
        const selected = m.id === currentId
        const rawFacts = []
        if (m.context) rawFacts.push(el('span', { class: 'num', text: m.context }))
        if (m.price) rawFacts.push(el('span', { class: 'num', text: m.price }))
        for (const ex of m.extra) rawFacts.push(el('span', { text: ex }))
        if (m.vision) rawFacts.push(el('span', { class: 'picker-vision' }, icon('image', 'ic-xs'), el('span', { text: 'Pictures' })))
        const facts = []
        rawFacts.forEach((node, fIdx) => {
          if (fIdx > 0) facts.push(el('span', { class: 'picker-fact-sep', 'aria-hidden': 'true', text: '·' }))
          facts.push(node)
        })
        const row = el('button', {
          type: 'button',
          id: 'model-opt-' + idx,
          class: 'picker-opt',
          role: 'option',
          tabindex: '-1',
          'data-model': m.id,
          'aria-selected': String(selected),
          'data-active': String(idx === 0),
          onpointerenter: () => setActive(idx),
          onclick: () => onPick(m.id),
        },
          el('span', { class: 'picker-opt-main' },
            el('span', { class: 'picker-opt-top' },
              el('span', { class: 'picker-opt-name', text: m.short }),
              m.aliasOf ? el('span', { class: 'picker-opt-alias', text: '-> ' + m.aliasOf })
                : (!sec.isProvider && m.provider && el('span', { class: 'picker-opt-maker', text: m.provider }))),
            facts.length > 0 && el('span', { class: 'picker-opt-facts' }, ...facts)),
          selected && el('span', { class: 'picker-check' }, icon('check', 'ic-sm')))
        optionEls.push(row)
        frag.append(row)
      })
    })
    listbox.replaceChildren(frag)
    activeIdx = 0
    if (optionEls.length) setActive(0)
  }

  searchInput.addEventListener('input', () => { query = searchInput.value; renderOptions() })
  const onKey = e => {
    if (e.key === 'ArrowDown') { e.preventDefault(); setActive(activeIdx + 1) }
    else if (e.key === 'ArrowUp') { e.preventDefault(); setActive(activeIdx - 1) }
    else if (e.key === 'Enter') { if (visible[activeIdx]) { e.preventDefault(); onPick(visible[activeIdx].id) } }
    else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); onCancel() }
  }
  searchInput.addEventListener('keydown', onKey)
  listbox.addEventListener('keydown', onKey)
  renderOptions()

  const timing = isWorking
    ? 'Used from the next step. The new model reads this chat once, which has a one-time cost.'
    : 'Used for your next message. The new model reads this chat once, which has a one-time cost.'
  const shell = el('div', { class: 'picker-shell' },
    showSearch && el('div', { class: 'picker-search-bar' }, el('span', { class: 'picker-search-ic' }, icon('search', 'ic-sm')), searchInput),
    hasPrices && el('p', { class: 'picker-legend', text: 'Prices are input / output per 1M tokens.' }),
    el('div', { class: 'picker-scroll' }, listbox),
    el('p', { class: 'picker-foot', text: timing }))
  return { shell, focusTarget: showSearch ? searchInput : listbox }
}

let wired = false
function wirePopovers(onSync) {
  if (wired) return
  wired = true
  popMode()?.addEventListener('toggle', e => {
    const open = e.newState === 'open'
    $('#btn-mode')?.setAttribute('aria-expanded', String(open))
    if (!open && !popModel()?.matches(':popover-open')) { onSync?.(); restoreCursor() }
  })
  popModel()?.addEventListener('toggle', e => {
    const open = e.newState === 'open'
    $('#btn-model')?.setAttribute('aria-expanded', String(open))
    if (!open && !popMode()?.matches(':popover-open')) { onSync?.(); restoreCursor() }
  })
}

export function openModeChooser({ currentMode, isWorking, onPick, onSync }) {
  wirePopovers(onSync)
  saveCursor()
  const btn = $('#btn-mode')
  if (usePopover(popMode())) {
    const pop = popMode()
    if (pop.matches(':popover-open')) { closePopovers(true); return }
    closePopovers(false)
    const { shell, focusTarget } = buildModePicker(currentMode, isWorking, id => { closePopovers(true); onPick(id) }, () => closePopovers(true))
    pop.replaceChildren(shell)
    positionFallback(pop, btn)
    pop.showPopover()
    btn?.setAttribute('aria-expanded', 'true')
    requestAnimationFrame(() => focusTarget.focus({ preventScroll: true }))
  } else {
    openSheetKind = 'mode'
    const finish = id => { closeSheet(); onPick(id) }
    const { shell, focusTarget } = buildModePicker(currentMode, isWorking, finish, () => closeSheet())
    sheet('Permission mode', shell)
    onSheetClose(() => { openSheetKind = ''; onSync?.(); restoreCursor() })
    if (mouse.matches) requestAnimationFrame(() => focusTarget.focus({ preventScroll: true }))
  }
}

export function openModelChooser({ currentModel, models, isWorking, onPick, onSync }) {
  wirePopovers(onSync)
  saveCursor()
  const btn = $('#btn-model')
  if (usePopover(popModel())) {
    const pop = popModel()
    if (pop.matches(':popover-open')) { closePopovers(true); return }
    closePopovers(false)
    const { shell, focusTarget } = buildModelPicker(currentModel, models, isWorking, id => { closePopovers(true); onPick(id) }, () => closePopovers(true))
    pop.replaceChildren(shell)
    positionFallback(pop, btn)
    pop.showPopover()
    btn?.setAttribute('aria-expanded', 'true')
    requestAnimationFrame(() => focusTarget.focus({ preventScroll: true }))
  } else {
    openSheetKind = 'model'
    const finish = id => { closeSheet(); onPick(id) }
    const { shell, focusTarget } = buildModelPicker(currentModel, models, isWorking, finish, () => closeSheet())
    sheet('Model', shell)
    onSheetClose(() => { openSheetKind = ''; onSync?.(); restoreCursor() })
    if (mouse.matches) requestAnimationFrame(() => focusTarget.focus({ preventScroll: true }))
  }
}
