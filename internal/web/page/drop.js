// Desktop file drag-and-drop onto an open conversation or the New Session sheet.
import { $, briefly, el, unheardOf } from './ui.js'

let chatTarget = null // { onDrop(files), onError(msg) }
let newSessionTarget = null // { box, canSend(), whyNot(), onDrop(files), onError(msg) }
let dragDepth = 0
let highlighted = null

export function setChatDrop(target) {
  if (highlighted && highlighted === $('.composer-box') && !target) clearReady()
  chatTarget = target
}

export function setNewSessionDrop(target) {
  if (highlighted && highlighted === newSessionTarget?.box) clearReady()
  newSessionTarget = target
}

function hasFiles(dt) {
  if (!dt) return false
  if (dt.types && Array.from(dt.types).includes('Files')) return true
  return !!(dt.files && dt.files.length > 0)
}

function isOffline() {
  return !navigator.onLine || unheardOf() || $('#app')?.classList.contains('is-offline')
}

function offlineMessage() {
  return !navigator.onLine
    ? 'Offline. Pictures cannot be sent until the network is back.'
    : 'This computer is not answering. Pictures cannot be sent right now.'
}

function resolveTarget() {
  if (!$('#door').hidden) {
    return { ok: false, where: 'door', reason: 'Sign in first to attach pictures.' }
  }
  if ($('#sheet')?.open) {
    if (newSessionTarget && newSessionTarget.box.isConnected) {
      if (isOffline()) return { ok: false, where: 'new', reason: offlineMessage() }
      if (newSessionTarget.canSend && !newSessionTarget.canSend()) {
        return { ok: false, where: 'new', reason: newSessionTarget.whyNot?.() || 'No folder is ready for a new session yet.' }
      }
      return { ok: true, box: newSessionTarget.box, onDrop: newSessionTarget.onDrop }
    }
    return { ok: false, where: 'sheet', reason: 'Close this dialog to attach pictures.' }
  }
  const view = $('#app')?.dataset.view
  if (isOffline()) {
    return { ok: false, where: view === 'chat' && $('#wrong') ? 'chat' : 'tip', inChat: view === 'chat', reason: offlineMessage() }
  }
  if (view !== 'chat') {
    return { ok: false, where: 'tip', inChat: false, reason: 'Open a conversation or New session first to attach pictures.' }
  }
  if ($('#chat-ask')) {
    return { ok: false, where: 'tip', inChat: true, reason: 'Answer the question above before attaching pictures.' }
  }
  const only = $('.only')?.textContent?.trim()
  if (only) {
    return { ok: false, where: 'tip', inChat: true, reason: only }
  }
  const box = $('.composer-box')
  if (!box || !chatTarget) {
    return { ok: false, where: 'tip', inChat: true, reason: 'No message can be sent to this conversation right now.' }
  }
  return { ok: true, box, onDrop: chatTarget.onDrop }
}

function showReady() {
  const res = resolveTarget()
  const next = res.ok ? res.box : null
  if (highlighted === next) return
  clearReady()
  if (next) {
    next.classList.add('is-drop-ready')
    highlighted = next
  }
}

function clearReady() {
  if (highlighted) {
    highlighted.classList.remove('is-drop-ready')
    highlighted = null
  }
}

function reportRefusal(res) {
  if (res.where === 'door') {
    const door = $('#door')
    let err = $('#wrong', door) || $('.err', door)
    if (!err) {
      err = el('p', { class: 'err', role: 'alert' })
      const card = $('.door-card', door) || door
      card.append(err)
    }
    err.textContent = res.reason
    return
  }
  if (res.where === 'new' && newSessionTarget?.onError) {
    newSessionTarget.onError(res.reason)
    return
  }
  if (res.where === 'sheet') {
    const err = $('#sheet .err')
    if (err) {
      err.textContent = res.reason
      return
    }
  }
  if (res.where === 'chat' && chatTarget?.onError) {
    chatTarget.onError(res.reason)
    return
  }
  briefly(res.reason, !!res.inChat)
}

export function initFileDrop() {
  addEventListener('dragenter', e => {
    if (!hasFiles(e.dataTransfer)) return
    e.preventDefault()
    dragDepth++
    showReady()
  })
  addEventListener('dragover', e => {
    if (!hasFiles(e.dataTransfer)) return
    e.preventDefault()
    try { e.dataTransfer.dropEffect = 'copy' } catch {}
    if (dragDepth === 0) dragDepth = 1
    showReady()
  })
  addEventListener('dragleave', e => {
    if (!hasFiles(e.dataTransfer)) return
    dragDepth = Math.max(0, dragDepth - 1)
    if (dragDepth === 0) clearReady()
  })
  addEventListener('drop', e => {
    if (!hasFiles(e.dataTransfer)) return
    e.preventDefault()
    dragDepth = 0
    clearReady()
    const dropped = e.dataTransfer?.files
    if (!dropped || !dropped.length) return
    const res = resolveTarget()
    if (!res.ok) {
      reportRefusal(res)
      return
    }
    res.onDrop(dropped)
  })
  for (const ev of ['dragend', 'blur', 'hashchange']) {
    addEventListener(ev, () => {
      dragDepth = 0
      clearReady()
    })
  }
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) {
      dragDepth = 0
      clearReady()
    }
  })
}
