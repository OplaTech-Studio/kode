// What kode asks, on the Home Focus Stage or inline in a conversation. All of what it is about
// can be read here, and an answer goes out with the digest of exactly that.
import { $, announce, briefly, draw, el, icon, makeAxo, sends, settle, settleSheet, sheet, unheardOf, until, wide, wireHScrollFades } from './ui.js'
import { ask } from './api.js'
import { block, diff } from './blocks.js'

// What is written to a question is kept until that is answered: a phone throws a page away that is out
// of sight for a while, and loads it anew.
const place = session => 'words:' + session
const load = (session, id) => {
  const kept = JSON.parse(localStorage.getItem(place(session)) || 'null')
  return kept && (!id || kept.id === id) ? kept : null
}

// leftWords takes what was written to a question of session that is not open any more: to that with id,
// or to any.
export function leftWords(session, id) {
  const kept = load(session, id)
  if (kept || !id) localStorage.removeItem(place(session))
  return kept ? kept.parts.map(p => p.custom).filter(Boolean).join('\n') : ''
}

// answering are the questions that this page has answered, or tries to, keyed by session and id.
export const answering = new Set()
export const answerKey = (session, id) => `${session}:${id}`

// unheard are the answers that nothing came back for, by their questions.
const unheard = new Map()

// byThisPage says whether the answer of this page is the one that closed question id, undefined when it
// has given none. kode counts the same answer once, and says so again when it is asked again.
export function byThisPage(id) {
  const given = unheard.get(id)
  if (!given) return undefined
  return ask('answer', given, { quietly: true }).then(() => { unheard.delete(id); return true }, () => { unheard.delete(id); return false })
}

// isPermanentDelete is true only when kode itself says a file is being permanently deleted.
function isPermanentDelete(q) {
  if (q.kind === 'delete' || q.fact) return true
  return !q.kind && /(?:^| · )Delete file\b/i.test(q.title || '')
}

function diffStats(blocks) {
  let adds = 0, dels = 0, lines = 0, files = 0
  for (const b of blocks || []) {
    if (b.k !== 'diff') continue
    files++
    for (const l of b.diff || []) {
      lines++
      if (l.k === 'a') adds++
      else if (l.k === 'd') dels++
    }
  }
  return { adds, dels, lines, files }
}

function commandLines(blocks) {
  const out = []
  for (const b of blocks || []) {
    if (b.k !== 'code') continue
    for (const line of b.lines || []) out.push(line.map(s => s.t).join(''))
  }
  return out
}

function isDiffBody(q) {
  return (q.body || []).length > 0 && (q.body || []).every(b => b.k === 'diff')
}

function isCodeBody(q) {
  return (q.body || []).length > 0 && (q.body || []).every(b => b.k === 'code')
}

function isCommandQuestion(q) {
  return q.kind === 'command'
}

function isEditQuestion(q) {
  return q.kind === 'edit' || (!q.kind && isDiffBody(q))
}

function renderNotes(notes) {
  return (notes || []).map(n => {
    const m = /^(Rule|Second model|Working model):\s*(.*)$/is.exec(n)
    if (m) {
      const isModel = /^working model$/i.test(m[1])
      return el('p', { class: isModel ? 'model-note' : 'policy-note' },
        el('span', { class: isModel ? 'model-note-tag' : 'policy-note-tag', text: m[1] + ':' }),
        document.createTextNode(m[2]))
    }
    return el('p', { class: 'policy-note', text: n })
  })
}

function diffLineRange(diffLines) {
  const ranges = []
  let lo = Infinity, hi = 0
  const flush = () => {
    if (hi > 0) ranges.push(lo === hi ? String(lo) : `${lo}\u2013${hi}`)
    lo = Infinity
    hi = 0
  }
  for (const l of diffLines || []) {
    if (l.k === 'm') {
      flush()
      continue
    }
    if (l.n > 0) {
      if (l.n < lo) lo = l.n
      if (l.n > hi) hi = l.n
    }
  }
  flush()
  if (!ranges.length) return ''
  if (ranges.length === 1) return ranges[0].includes('\u2013') ? `lines ${ranges[0]}` : `line ${ranges[0]}`
  if (ranges.length === 2) return `lines ${ranges[0]}, ${ranges[1]}`
  return `lines ${ranges[0]}, ${ranges[1]} + ${ranges.length - 2} more`
}

export function railSummary(q) {
  if (q.parts?.length) return el('div', { class: 'rail-card-summary' }, el('span', { class: 'cut', text: `${q.parts.length} ${q.parts.length === 1 ? 'question' : 'questions'}` }))
  if (isDiffBody(q)) {
    const st = diffStats(q.body)
    const first = q.body[0]?.says || q.from || 'file'
    const files = q.files || st.files
    const lines = q.lines || st.lines
    const label = files > 1 ? `${first} + ${files - 1} more ${files - 1 === 1 ? 'file' : 'files'}` : first
    const range = files === 1 ? diffLineRange(q.body[0]?.diff) : ''
    const meta = range ? `· ${range} · 1 file` : `· ${lines} ${lines === 1 ? 'line' : 'lines'}`
    return el('div', { class: 'rail-card-summary' },
      el('span', { class: 'cut', text: label }),
      el('span', { class: 'rail-summary-meta num', text: meta }))
  }
  if (isCodeBody(q)) {
    const lines = commandLines(q.body)
    const total = q.lines || lines.length
    if (total > 1) {
      const head = isCommandQuestion(q) ? `${total}-line command ·` : `${total} lines ·`
      return el('div', { class: 'rail-card-summary' },
        el('span', { class: 'rail-summary-meta num', text: head }),
        el('span', { class: 'cut', text: lines[0] || '' }))
    }
    const text = lines[0] || q.asks || ''
    return text ? el('div', { class: 'rail-card-summary' }, el('span', { class: 'cut', text })) : null
  }
  return q.from ? el('div', { class: 'rail-card-summary' }, el('span', { class: 'cut', text: q.from })) : null
}

function primaryYesLabel(q, opt) {
  const clean = opt.label.replaceAll('`', '')
  if (clean !== 'Yes') return clean
  if (isPermanentDelete(q)) return 'Delete file'
  if (isEditQuestion(q)) return 'Allow edit'
  if (q.kind === 'move') return 'Move file'
  if (isCommandQuestion(q)) return 'Run command'
  if (q.kind === 'plan') return 'Approve plan'
  return 'Allow'
}

function secondaryYesLabel(opt) {
  const clean = opt.label.replaceAll('`', '')
  if (/^Yes,\s*allow all edits this session$/i.test(clean)) return 'Allow all edits this session'
  return clean
}

function settlePhrase(q, answer) {
  if (answer.answers) return 'Answered.'
  const no = q.options?.at(-1)
  if (no && answer.option === no.n) return 'Declined.'
  if (isEditQuestion(q)) return 'Edit allowed.'
  if (isCommandQuestion(q)) return 'Command allowed.'
  return 'Allowed.'
}

function openDeclineSheet(session, q, noOpt, send, keep, onClose) {
  const isDelete = isPermanentDelete(q)
  const saved = load(session, q.id)?.parts?.[0]?.custom || ''
  const wrong = el('p', { class: 'err', role: 'alert' })
  const input = el('textarea', {
    class: 'sheet-field',
    rows: 3,
    'aria-label': 'What should kode do instead',
    placeholder: 'What should kode do instead? (optional)',
    value: saved,
    oninput: () => {
      const text = input.value.trim()
      if (text) keep([{ custom: text }])
      else localStorage.removeItem(place(session))
      onClose?.()
    },
    onkeydown: sends(() => submit()),
  })
  const opened = Date.now()
  let busy = false
  const submit = async () => {
    if (busy || Date.now() - opened < settle) return
    busy = true
    wrong.textContent = ''
    sendBtn.disabled = true
    const ok = await send({ option: noOpt.n, note: input.value.trim() }, err => { wrong.textContent = err })
    busy = false
    sendBtn.disabled = false
    if (ok && d.open) d.close()
  }
  const cancelBtn = el('button', {
    type: 'button',
    class: 'btn btn-quiet',
    text: 'Cancel',
    autofocus: true,
    onclick: () => { if (Date.now() - opened >= settle) d.close() },
  })
  const sendBtn = el('button', {
    type: 'button',
    class: 'btn btn-primary',
    text: 'Send decline',
    disabled: unheardOf(),
    onclick: submit,
  })
  const d = sheet(isDelete ? 'Decline command' : 'Decline',
    el('p', { class: 'sheet-sub', text: isDelete ? 'The action will not run. Leave a short note if kode should try another way.' : 'Nothing will change. Leave a note if kode should try another way.' }),
    input, wrong,
    el('div', { class: 'action-pair', 'data-equal': 'true' }, cancelBtn, sendBtn))
  d.dataset.forQuestion = q.id
  d.syncOffline = isOff => {
    sendBtn.disabled = busy || isOff
    if (!isOff && wrong.textContent) wrong.textContent = ''
  }
  settleSheet()
  requestAnimationFrame(() => input.focus({ preventScroll: true }))
  const reveal = () => { if (d.open) setTimeout(() => input.scrollIntoView({ block: 'center' }), 50) }
  visualViewport?.addEventListener('resize', reveal)
  d.addEventListener('close', () => { delete d.dataset.forQuestion; delete d.syncOffline; visualViewport?.removeEventListener('resize', reveal); onClose?.() }, { once: true })
}

function setAxoMood(axo, mood) {
  if (!axo) return
  const norm = mood === 'error' ? 'alert' : mood
  if (axo.dataset.mood === norm) return
  const frame = mood === 'typing' ? 'typing_a' : norm
  axo.dataset.mood = norm
  axo.dataset.look = frame
  draw(axo, frame)
}

// compactHomeFallback renders a Direction B Focus Stage card when a session is waiting but its
// full PageQuestion has not been fetched (or GET /api/question is not yet served).
export function compactHomeFallback(row, queueTotal, openOnRight) {
  const off = unheardOf()
  const deck = el('div', { class: 'stage-deck', 'data-session': row.id })
  const axo = makeAxo(off ? 'sleep' : 'idle', 'axo-perch')
  const perch = el('div', { class: 'stage-perch' },
    axo,
    el('span', { class: 'stage-queue-pill num', text: queueTotal > 1 ? `1 of ${queueTotal}` : 'Needs you' }))
  const card = el('article', { class: 'decision-card', 'aria-labelledby': 'home-decision-heading' },
    el('a', { class: 'decision-origin', href: '#chat/' + encodeURIComponent(row.id) },
      el('span', { class: 'decision-origin-text', text: row.title }),
      icon('chevron', 'ic-xs')),
    el('div', { class: 'decision-title-row' },
      el('h1', { class: 'decision-title', id: 'home-decision-heading', text: row.now || 'kode has a question' })),
    el('p', { class: 'policy-note', text: 'Open this session to read the full request before answering.' }),
    openOnRight
      ? el('div', { class: 'rail-open-badge' }, el('span', { class: 'pulse-dot', 'aria-hidden': 'true' }), el('span', { text: 'Open on the right for full review' }))
      : el('a', { class: 'btn btn-primary', href: '#chat/' + encodeURIComponent(row.id), text: 'Review' }))
  deck.append(perch, card)
  deck.syncOffline = () => setAxoMood(axo, unheardOf() ? 'sleep' : 'idle')
  return deck
}

// question makes the Direction B view of q, either on the Home Focus Stage (opts.home = true)
// or inline in the chat pane. gone is called once it is closed (with why when answered elsewhere,
// or with { approved, phrase } when answered by this page).
export function question(session, q, gone, opts = {}) {
  const inHome = !!opts.home
  const wideRail = inHome && wide.matches
  const off = unheardOf()
  const isDelete = isPermanentDelete(q)
  const wrong = el('p', { class: 'err', role: 'alert' })
  const headingId = inHome ? 'home-decision-heading' : 'ask-q'
  const headingText = q.asks || (q.parts?.length > 1 ? `kode has ${q.parts.length} questions` : 'kode has a question')
  const titleEl = el('h1', { class: 'decision-title', id: headingId, tabindex: -1, text: headingText })

  let root = null
  let sending = false
  const key = answerKey(session, q.id)
  const send = async (answer, onErr) => {
    if (sending || answering.has(key) || root.classList.contains('early')) return false
    if (unheardOf()) {
      const msg = 'The computer is not answering right now. Try again once it reconnects.'
      wrong.textContent = msg
      onErr?.(msg)
      return false
    }
    sending = true
    root.setAttribute('aria-busy', 'true')
    wrong.textContent = ''
    answering.add(key)
    const given = { session, question: q.id, digest: q.digest, ...answer }
    unheard.delete(q.id)
    try {
      await ask('answer', given)
      localStorage.removeItem(place(session))
      const no = q.options?.at(-1)
      const approved = answer.answers ? true : !(no && answer.option === no.n)
      const phrase = settlePhrase(q, answer)
      announce(phrase)
      gone('', { approved, phrase })
      setTimeout(() => answering.delete(key), 3000)
      return true
    } catch (problem) {
      if (problem.code === 'answered') {
        answering.delete(key)
        gone(problem.message)
        return true
      }
      answering.delete(key)
      if (problem.code === 'lost') unheard.set(q.id, given)
      const msg = problem.code === 'lost' ? 'kode did not answer, so this may not have arrived. Answer once more: the first one that arrives counts.' : problem.message
      wrong.textContent = msg
      onErr?.(msg)
      return false
    } finally {
      sending = false
      root.removeAttribute('aria-busy')
    }
  }

  const kept = load(session, q.id)?.parts
  const keep = parts => localStorage.setItem(place(session), JSON.stringify({ id: q.id, parts }))

  // Countdown line
  const left = q.ends ? el('p', { class: 'countdown-line num' }) : null
  if (left) {
    const count = () => {
      const when = until(q.ends)
      left.textContent = 'Without an answer ' + (q.again ? `the second model is asked again ${when}.` : `this is refused ${when}, and kode goes on.`)
    }
    count()
    const timer = setInterval(() => root.isConnected ? count() : clearInterval(timer), 1000)
  }

  // Title row with diff stats if diff question
  const stats = isDiffBody(q) ? diffStats(q.body) : null
  const titleRow = el('div', { class: 'decision-title-row' }, titleEl)
  if (stats && (stats.adds || stats.dels)) {
    titleRow.append(el('span', { class: 'diff-stat num', 'aria-label': `${stats.adds} lines added, ${stats.dels} lines removed` },
      stats.adds ? el('span', { class: 'stat-add', text: '+' + stats.adds }) : null,
      stats.dels ? el('span', { class: 'stat-del', text: '-' + stats.dels }) : null))
  }

  // Wide left rail shows compact summary + Review button (full diff opens on right 68ch pane).
  if (wideRail) {
    const deck = el('div', { class: 'stage-deck ask early', 'data-session': session, role: 'group', 'aria-labelledby': headingId })
    root = deck
    const axo = makeAxo(off ? 'sleep' : isDelete ? 'alert' : 'idle', 'axo-perch')
    const perch = el('div', { class: 'stage-perch' },
      axo,
      el('span', { class: 'stage-queue-pill num', text: (opts.queueTotal || 1) > 1 ? `1 of ${opts.queueTotal}` : 'Needs you' }))
    const summary = railSummary(q)
    const no = q.options?.at(-1)
    const declineLabel = () => no.note ? (load(session, q.id)?.parts?.[0]?.custom ? 'Decline… (draft)' : 'Decline…') : 'Decline'
    const declineBtn = no && el('button', {
      type: 'button',
      class: 'btn btn-quiet',
      text: declineLabel(),
      disabled: off,
      onclick: () => no.note ? openDeclineSheet(session, q, no, send, keep, () => { declineBtn.textContent = declineLabel() }) : send({ option: no.n }),
    })
    const reviewBtn = el('a', { class: 'btn btn-primary', href: '#chat/' + encodeURIComponent(session), text: 'Review' })
    const railActions = opts.openOnRight
      ? el('div', { class: 'rail-open-badge' }, el('span', { class: 'pulse-dot', 'aria-hidden': 'true' }), el('span', { text: 'Open on the right for full review' }))
      : declineBtn
        ? el('div', { class: 'action-pair', 'data-equal': 'true' }, declineBtn, reviewBtn)
        : reviewBtn
    const card = el('article', { class: 'decision-card' },
      el('a', { class: 'decision-origin', href: '#chat/' + encodeURIComponent(session) },
        el('span', { class: 'decision-origin-text', text: opts.title || session }),
        icon('chevron', 'ic-xs')),
      titleRow,
      summary,
      isDelete && el('p', { class: 'certain-fact', text: q.fact || 'It deletes the file. It does not go to the Trash.' }),
      left,
      ...renderNotes(q.notes),
      railActions,
      wrong)
    deck.append(perch, card)
    setTimeout(() => deck.classList.remove('early'), settle)
    deck.arrived = () => titleEl.focus({ preventScroll: true })
    deck.syncOffline = () => {
      const isOff = unheardOf()
      setAxoMood(axo, isOff ? 'sleep' : isDelete ? 'alert' : 'idle')
      if (declineBtn) declineBtn.disabled = isOff
      if ($('#sheet')?.dataset.forQuestion === q.id) $('#sheet').syncOffline?.(isOff)
    }
    return deck
  }

  // Full evidence + fold/scroll Whole lock (used on mobile Home Focus Stage AND Chat pane!)
  let folded = false
  let scrollTarget = null
  let seenEnd = false
  let seenRight = new WeakSet()
  const lockHint = el('p', { class: 'lock-hint', hidden: true })
  const evidenceWrap = el('div', { class: 'ask-evidence' })
  const yesButtons = []

  const collectHScrollers = () => {
    const list = []
    if (scrollTarget) list.push(scrollTarget)
    for (const node of evidenceWrap.querySelectorAll('.wide-one, .table-wrap, .code-pre, .diff-slab, .math-inline.is-wide')) {
      if (!list.includes(node)) list.push(node)
    }
    return list
  }

  const wireHScroller = node => {
    if (node.dataset.wholeH) return
    node.dataset.wholeH = '1'
    node.addEventListener('scroll', updateWholeLock, { passive: true })
    new ResizeObserver(updateWholeLock).observe(node)
  }

  const updateWholeLock = () => {
    const measured = !!scrollTarget && scrollTarget.clientHeight > 0
    const hScrollers = collectHScrollers()
    hScrollers.forEach(wireHScroller)
    const wideNodes = hScrollers.filter(n => n.clientWidth > 0 && n.scrollWidth > n.clientWidth + 4)
    for (const n of wideNodes) {
      if (n.scrollWidth - n.scrollLeft - n.clientWidth < 6) seenRight.add(n)
    }
    const needH = wideNodes.some(n => !seenRight.has(n))
    const scrollable = measured && scrollTarget.scrollHeight > scrollTarget.clientHeight + 4
    const mustRead = !!q.whole || folded || expanded || needH || (!!scrollTarget && (!measured || scrollable))
    if (!mustRead) {
      lockHint.hidden = true
      yesButtons.forEach(b => { b.disabled = unheardOf() })
      return
    }
    if (folded) {
      lockHint.hidden = false
      yesButtons.forEach(b => { b.disabled = true })
      return
    }
    if (!scrollTarget) {
      lockHint.hidden = true
      yesButtons.forEach(b => { b.disabled = unheardOf() })
      return
    }
    const atBottom = scrollTarget.scrollHeight - scrollTarget.scrollTop - scrollTarget.clientHeight < 6
    if (measured && atBottom) seenEnd = true
    if (seenEnd && !needH) {
      lockHint.hidden = true
      yesButtons.forEach(b => { b.disabled = unheardOf() })
    } else {
      lockHint.textContent = needH
        ? 'Scroll across and to the end to read all of it before allowing.'
        : 'Scroll to the end to read all of it before allowing.'
      lockHint.hidden = false
      yesButtons.forEach(b => { b.disabled = true })
    }
  }

  let expanded = false
  const renderEvidence = () => {
    evidenceWrap.replaceChildren()
    scrollTarget = null
    folded = false
    seenEnd = false
    seenRight = new WeakSet()
    if (!q.body?.length) {
      if (isDelete) {
        evidenceWrap.append(el('p', { class: 'certain-fact', text: q.fact || 'It deletes the file. It does not go to the Trash.' }))
      }
      updateWholeLock()
      return
    }

    if (isDiffBody(q)) {
      const filesCount = q.files || q.body.length
      const totalLines = q.lines || stats.lines
      const foldLimit = inHome ? 6 : 10
      const shouldFold = !expanded && (filesCount > 1 || totalLines > (inHome ? 6 : 16))
      folded = shouldFold
      const blocksToShow = shouldFold ? [q.body[0]] : q.body
      const slab = el('div', { class: shouldFold ? 'diff-slab is-folded' : 'diff-slab', role: 'region', 'aria-label': 'Proposed changes', tabindex: '0' })
      let shownLines = 0
      let maxLn = 0
      const multiFile = filesCount > 1 || q.body.length > 1
      blocksToShow.forEach((b, bIdx) => {
        if (multiFile || (b.says && !(q.asks || q.title || '').includes(b.says))) {
          const bst = multiFile ? diffStats([b]) : null
          slab.append(el('div', { class: 'diff-file-sep' },
            el('span', { class: 'cut', text: b.says || `File ${bIdx + 1}` }),
            bst && el('span', { class: 'diff-stat num' },
              bst.adds ? el('span', { class: 'stat-add', text: '+' + bst.adds }) : null,
              bst.dels ? el('span', { class: 'stat-del', text: '-' + bst.dels }) : null)))
        }
        const lines = shouldFold ? (b.diff || []).slice(0, foldLimit) : (b.diff || [])
        shownLines += lines.length
        const rows = []
        for (const l of lines) {
          if (l.n > maxLn) maxLn = l.n
          const cls = 'diff-line' + (l.k === 'a' ? ' is-add' : l.k === 'd' ? ' is-del' : l.k === 'm' ? ' is-meta' : '')
          const sig = l.k === 'a' ? '+' : l.k === 'd' ? '-' : ' '
          rows.push(el('div', { class: cls },
            el('span', { class: 'diff-ln num', text: l.n ? String(l.n) : '' }),
            el('span', { class: 'diff-sig', text: sig }),
            el('span', { class: 'diff-code', text: l.t })))
        }
        slab.append(el('div', { class: 'diff-lines' }, rows))
      })
      slab.style.setProperty('--ln-ch', String(Math.max(3, String(maxLn || 1).length)))
      evidenceWrap.append(slab)
      scrollTarget = slab
      if (shouldFold) {
        const hiddenLines = Math.max(1, totalLines - shownLines)
        const label = filesCount > 1 ? `Show all ${filesCount} files (${hiddenLines} lines hidden)` : `Show all ${totalLines} lines (${hiddenLines} hidden)`
        lockHint.textContent = filesCount > 1 ? `Open all ${filesCount} files before allowing this edit.` : `Open all ${totalLines} lines before allowing this edit.`
        evidenceWrap.append(el('button', {
          type: 'button',
          class: 'reveal-btn',
          onclick: () => {
            expanded = true
            renderEvidence()
            announce(filesCount > 1 ? `All ${filesCount} files shown.` : `All ${totalLines} lines shown.`)
          },
        }, el('span', { text: label }), icon('down', 'ic-xs')))
      } else if (expanded) {
        evidenceWrap.append(el('p', { class: 'hidden-count num', text: filesCount > 1 ? `All ${filesCount} files shown (${totalLines} lines)` : `All ${totalLines} lines shown` }))
      }
    } else if (isCodeBody(q)) {
      const lines = commandLines(q.body)
      const total = q.lines || lines.length
      const shouldFold = !expanded && total > 6
      folded = shouldFold
      const visible = shouldFold ? lines.slice(0, 4) : lines
      const slab = el('pre', { class: 'cmd-slab', role: 'region', 'aria-label': isCommandQuestion(q) ? 'Command to run' : 'Details', tabindex: '0', text: visible.join('\n') })
      evidenceWrap.append(slab)
      scrollTarget = slab
      if (shouldFold) {
        const hidden = Math.max(1, total - visible.length)
        lockHint.textContent = isCommandQuestion(q) ? `Open all ${total} lines before running this command.` : `Open all ${total} lines before allowing.`
        evidenceWrap.append(el('button', {
          type: 'button',
          class: 'reveal-btn',
          onclick: () => {
            expanded = true
            renderEvidence()
            announce(`All ${total} lines shown.`)
          },
        }, el('span', { text: `Show all ${total} lines (${hidden} hidden)` }), icon('down', 'ic-xs')))
      } else if (expanded) {
        evidenceWrap.append(el('p', { class: 'hidden-count num', text: `All ${total} lines shown` }))
      }
    } else {
      const slab = el('div', { class: 'plan-slab it', role: 'region', 'aria-label': 'What it is about', tabindex: '0' },
        q.body.flatMap(b => b.k === 'diff' ? [q.body.length > 1 && b.says && el('p', { class: 'foot', text: b.says }), diff(b.diff)] : block(b)))
      evidenceWrap.append(slab)
      scrollTarget = slab
    }

    if (isDelete) {
      evidenceWrap.append(el('p', { class: 'certain-fact', text: q.fact || 'It deletes the file. It does not go to the Trash.' }))
    }

    if (scrollTarget) {
      scrollTarget.addEventListener('scroll', updateWholeLock, { passive: true })
      new ResizeObserver(updateWholeLock).observe(scrollTarget)
    }
    wireHScrollFades(evidenceWrap)
    updateWholeLock()
  }

  let controls = []
  let partsView = null
  let syncPartsFn = null
  let leaveBtn = null
  let refusalBtn = null
  if (q.parts?.length) {
    const parts = q.parts.map((p, n) => {
      const kind = p.multi ? 'checkbox' : 'radio'
      const groupName = `${inHome ? 'home' : 'chat'}-q-${session}-${n}`
      const choices = (p.options || []).map(o => el('input', {
        type: kind,
        class: p.multi ? 'choice-check' : 'choice-radio',
        name: groupName,
        value: o.label,
        checked: !!kept?.[n]?.selected?.includes(o.label),
        onchange: () => { if (!p.multi) other.value = ''; syncParts() },
      }))
      const other = el('textarea', {
        class: 'choice-other',
        rows: 1,
        'aria-label': choices.length ? `Other answer for ${p.question}` : p.question,
        placeholder: choices.length ? 'Something else…' : 'Your answer',
        value: kept?.[n]?.custom || '',
        oninput: () => { if (!p.multi && other.value.trim()) choices.forEach(c => { c.checked = false }); syncParts() },
      })
      const said = () => ({ header: p.header, question: p.question, selected: choices.filter(c => c.checked).map(c => c.value), custom: other.value.trim() })
      const legendText = q.parts.length > 1 ? `${n + 1}. ${p.question}` : p.question
      const view = el('fieldset', { class: 'q-part' },
        el('legend', { class: 'q-part-legend' }, el('span', { text: legendText }), p.multi && el('span', { class: 'q-part-hint', text: 'Pick any' })),
        choices.length > 0 && el('div', { class: 'choice-list', role: p.multi ? 'group' : 'radiogroup', 'aria-label': p.question },
          choices.map((c, i) => el('label', { class: 'choice-row' }, c,
            el('span', { class: 'choice-text' },
              el('span', { class: 'choice-title', text: p.options[i].label }),
              p.options[i].description && el('span', { class: 'choice-desc', text: p.options[i].description }))))),
        other)
      return { said, view }
    })
    const go = el('button', { type: 'button', class: 'btn btn-primary', text: 'Send', disabled: true, onclick: () => send({ answers: parts.map(p => p.said()) }) })
    const leave = el('button', {
      type: 'button',
      class: 'btn btn-quiet',
      text: 'You decide',
      disabled: off,
      onclick: () => send({ answers: parts.map(p => p.said()).map(a => a.selected.length || a.custom ? a : { ...a, custom: 'You decide.' }) }),
    })
    const syncParts = () => {
      const all = parts.map(p => p.said())
      go.disabled = unheardOf() || !all.every(a => a.selected.length || a.custom)
      if (all.some(a => a.selected.length || a.custom)) keep(all)
      else if (load(session, q.id)) localStorage.removeItem(place(session))
    }
    syncPartsFn = syncParts
    leaveBtn = leave
    syncParts()
    partsView = el('div', { class: 'q-parts' }, parts.map(p => p.view))
    controls = [el('div', { class: 'action-pair', 'data-equal': 'true' }, leave, go)]
  } else {
    const no = q.options?.at(-1), yes = (q.options || []).slice(0, -1)
    const refusalLabel = () => no.note ? (load(session, q.id)?.parts?.[0]?.custom ? 'Decline… (draft)' : 'Decline…') : 'Decline'
    const refusal = no && el('button', {
      type: 'button',
      class: 'btn btn-quiet',
      text: refusalLabel(),
      disabled: off,
      onclick: () => no.note ? openDeclineSheet(session, q, no, send, keep, () => { refusal.textContent = refusalLabel() }) : send({ option: no.n }),
    })
    refusalBtn = refusal
    const makeYes = (o, cls, text) => {
      const b = el('button', {
        type: 'button',
        class: cls,
        text,
        'data-whole': q.whole || isDiffBody(q) || isCodeBody(q) ? '' : null,
        disabled: off || !!q.whole || !!q.body?.length,
        onclick: () => send({ option: o.n }),
      })
      yesButtons.push(b)
      return b
    }
    const primary = yes[0] && makeYes(yes[0], isDelete ? 'btn btn-danger' : 'btn btn-primary', primaryYesLabel(q, yes[0]))
    const rest = yes.slice(1).map(o => makeYes(o, 'btn-session-link', secondaryYesLabel(o)))
    const pair = primary && refusal
      ? el('div', { class: 'action-pair', 'data-equal': isDelete ? 'true' : null }, refusal, primary)
      : primary || refusal
    controls = [lockHint, pair, ...rest].filter(Boolean)
  }

  const axo = makeAxo(off ? 'sleep' : isDelete ? 'alert' : 'idle', 'axo-perch')
  if (inHome) {
    root = el('div', { class: 'stage-deck ask early', 'data-session': session, role: 'group', 'aria-labelledby': headingId })
    const perch = el('div', { class: 'stage-perch' },
      axo,
      el('span', { class: 'stage-queue-pill num', text: (opts.queueTotal || 1) > 1 ? `1 of ${opts.queueTotal}` : 'Needs you' }))
    const card = el('article', { class: 'decision-card' },
      el('a', { class: 'decision-origin', href: '#chat/' + encodeURIComponent(session) },
        el('span', { class: 'decision-origin-text', text: opts.title || session }),
        icon('chevron', 'ic-xs')),
      titleRow,
      q.from && !isDiffBody(q) && el('p', { class: 'foot from', text: q.from }),
      evidenceWrap,
      left,
      partsView,
      ...renderNotes(q.notes),
      ...controls,
      wrong)
    root.append(perch, card)
  } else {
    root = el('section', { class: 'chat-ask-body ask early', role: 'group', 'aria-labelledby': headingId },
      axo,
      q.from && !isDiffBody(q) && el('p', { class: 'foot from', text: q.from }),
      titleRow,
      evidenceWrap,
      left,
      partsView,
      ...renderNotes(q.notes),
      wrong,
      el('div', { class: 'chat-ask-actions' }, ...controls))
  }

  renderEvidence()
  setTimeout(() => root.classList.remove('early'), settle)
  root.arrived = () => titleEl.focus({ preventScroll: true })
  root.syncOffline = () => {
    const isOff = unheardOf()
    setAxoMood(axo, isOff ? 'sleep' : isDelete ? 'alert' : 'idle')
    if (syncPartsFn) {
      syncPartsFn()
      if (leaveBtn) leaveBtn.disabled = isOff
    } else {
      if (refusalBtn) refusalBtn.disabled = isOff
      updateWholeLock()
    }
    if ($('#sheet')?.dataset.forQuestion === q.id) $('#sheet').syncOffline?.(isOff)
  }
  return root
}

// answeredElsewhere says so for a moment, when a question goes away that was still to be answered.
export const answeredElsewhere = (why = 'This was answered elsewhere.') => briefly(why)
