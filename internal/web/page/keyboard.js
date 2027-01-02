// Keeps the viewport and header still when the software keyboard of a phone opens or closes.
// On touch WebKit (iOS/iPadOS), focusing a field near the bottom makes the browser scroll the
// whole page up before visualViewport reports the keyboard height. Focusing a hidden proxy at
// the top first opens the keyboard without any page scroll; once visualViewport reports the
// real height, the shell shrinks to fit and focus moves to the real field, which is now above
// the keyboard.

const sight = visualViewport
const root = document.documentElement
const ios = !!(sight && CSS.supports('-webkit-touch-callout', 'none') && matchMedia('(pointer: coarse)').matches)
const reducedMotion = matchMedia('(prefers-reduced-motion: reduce)')
const fieldSelector = 'textarea, input:not([type=file],[type=checkbox],[type=radio],[type=button],[type=submit],[type=reset],[type=range],[type=color])'

function pin(name, px) {
  const val = Math.round(px) + 'px'
  if (root.style.getPropertyValue(name) !== val) root.style.setProperty(name, val)
}

function revealInScroller(el) {
  for (let p = el?.parentElement; p && p !== document.body; p = p.parentElement) {
    if (p.scrollHeight <= p.clientHeight + 1) continue
    const oy = getComputedStyle(p).overflowY
    if (oy !== 'auto' && oy !== 'scroll') continue
    const er = el.getBoundingClientRect()
    const pr = p.getBoundingClientRect()
    if (er.bottom > pr.bottom) p.scrollTop += er.bottom - pr.bottom + 8
    else if (er.top < pr.top) p.scrollTop -= pr.top - er.top + 8
  }
}

function revealAsk() {
  const typing = document.activeElement?.closest?.('.ask textarea')
  if (typing) setTimeout(() => [typing.closest('.q-part'), typing].forEach(e => e?.scrollIntoView({ block: 'nearest' })), 50)
}

let wasKeyboardOpenForImpl = el => !!el && document.activeElement === el
let onSheetShownImpl = () => {}
let onSheetHiddenImpl = () => {}

export const wasKeyboardOpenFor = el => wasKeyboardOpenForImpl(el)
export const onSheetShown = dialog => onSheetShownImpl(dialog)
export const onSheetHidden = () => onSheetHiddenImpl()

if (!ios) {
  sight?.addEventListener('resize', () => {
    if (sight.scale > 1.01) return
    root.style.setProperty('--high', sight.height + 'px')
    scrollTo(0, 0)
    revealAsk()
  })
} else {
  const nativeFocus = HTMLElement.prototype.focus
  const decoy = document.createElement('textarea')
  decoy.setAttribute('aria-hidden', 'true')
  decoy.tabIndex = -1
  decoy.className = 'kb-proxy'
  document.body.append(decoy)

  let pending = null
  let until = 0
  let raf = 0
  let blurTimer = 0
  let closeTimer = 0
  let openTimer = 0
  let openSince = 0
  let opening = false
  let lastFieldBeforeTap = null
  let lastFieldAt = 0
  let lastBlurField = null
  let lastBlurAt = 0
  let sheetOpenedAt = 0
  let sheetBlurAt = 0

  const isField = el => el instanceof HTMLElement && el !== decoy && el.matches(fieldSelector) && !el.disabled && !el.readOnly
  const openHeight = () => root.clientHeight - sight.height > 100 // a keyboard takes >100px in both portrait and landscape

  function fitSheet(openEl) {
    const d = openEl || document.querySelector('dialog.sheet-dialog[open]')
    if (!d) {
      const any = document.querySelector('dialog.sheet-dialog')
      if (any) {
        any.style.removeProperty('bottom')
        any.style.removeProperty('max-height')
        delete any.dataset.lifted
        delete any.dataset.tight
      }
      return
    }
    const all = root.clientHeight
    const h = sight.height
    const top = Math.max(0, sight.offsetTop)
    const fieldInSheet = (pending && d.contains(pending)) ||
      (isField(document.activeElement) && d.contains(document.activeElement)) ||
      (document.activeElement === decoy && d.contains(decoy))
    const keys = openHeight()
    const now = performance.now()
    const smallBar = !keys && (all - h - top > 2)
    const stillUp = smallBar || (keys && (fieldInSheet || (now - sheetOpenedAt > 650 && now - sheetBlurAt > 650)))
    const useH = stillUp ? h : all
    const bottom = stillUp ? Math.max(0, all - h - top) : 0
    const centeredModal = !stillUp && innerWidth >= 900 && innerHeight >= 560
    if (centeredModal) {
      d.style.removeProperty('bottom')
      d.style.removeProperty('max-height')
    } else {
      const bottomPx = Math.round(bottom) + 'px'
      if (d.style.bottom !== bottomPx) d.style.bottom = bottomPx
      const tight = useH < 260
      const maxH = tight
        ? `calc(${Math.round(useH)}px - env(safe-area-inset-top, 0px) - 4px)`
        : `min(${Math.round(useH * 0.9)}px, calc(${Math.round(useH)}px - env(safe-area-inset-top, 0px) - 12px))`
      if (d.style.maxHeight !== maxH) d.style.maxHeight = maxH
      if (tight) d.dataset.tight = '1'
      else delete d.dataset.tight
    }
    if (bottom > 40) d.dataset.lifted = '1'
    else delete d.dataset.lifted
    if (centeredModal) delete d.dataset.tight
  }

  wasKeyboardOpenForImpl = el => {
    if (!el) return false
    if (document.activeElement === el || pending === el) return true
    const now = performance.now()
    if (lastFieldBeforeTap === el && now - lastFieldAt < 700) return true
    if (lastBlurField === el && now - lastBlurAt < 700) return true
    return false
  }

  onSheetShownImpl = dialog => {
    sheetOpenedAt = performance.now()
    // Cancel any in-flight keyboard handoff for a field now inert behind the modal sheet.
    if (pending && (!dialog || !dialog.contains(pending))) {
      pending = null
      clearTimeout(openTimer)
      openTimer = 0
      opening = false
      root.classList.remove('keys-in')
      if (document.activeElement === decoy) decoy.blur()
      if (decoy.parentElement !== document.body) document.body.append(decoy)
    }
    if (isField(document.activeElement) && (!dialog || !dialog.contains(document.activeElement))) {
      document.activeElement.blur()
    }
    fitSheet(dialog)
    follow(1000)
  }

  onSheetHiddenImpl = () => {
    if (decoy.parentElement !== document.body) document.body.append(decoy)
    fitSheet()
    follow(600)
  }

  function applyOpen() {
    const all = root.clientHeight
    const h = sight.height
    const top = Math.max(0, sight.offsetTop)
    pin('--high', h)
    pin('--top', top)
    pin('--covered', Math.max(0, all - h - top))
    root.classList.add('keys')
    root.classList.toggle('keys-tight', h < 160)
  }

  function clearOpen() {
    clearTimeout(closeTimer)
    closeTimer = 0
    clearTimeout(openTimer)
    openTimer = 0
    opening = false
    root.classList.remove('keys', 'keys-in', 'keys-out', 'keys-tight')
    for (const name of ['--high', '--top', '--covered']) root.style.removeProperty(name)
    if (scrollY) scrollTo(0, 0)
  }

  function beginClose() {
    clearTimeout(openTimer)
    openTimer = 0
    opening = false
    root.classList.remove('keys-in')
    if (!root.classList.contains('keys')) {
      clearOpen()
      return
    }
    if (reducedMotion.matches) {
      clearOpen()
      return
    }
    clearTimeout(closeTimer)
    root.classList.add('keys-out')
    pin('--high', root.clientHeight)
    pin('--top', 0)
    pin('--covered', 0)
    closeTimer = setTimeout(clearOpen, 230)
  }

  function finishHandoff() {
    clearTimeout(openTimer)
    openTimer = 0
    opening = false
    root.classList.remove('keys-in')
    if (!pending) return
    const target = pending
    pending = null
    const openDialog = document.querySelector('dialog[open]')
    if (!target.isConnected || (openDialog && !openDialog.contains(target))) {
      decoy.blur()
      return
    }
    const typed = decoy.value
    decoy.value = ''
    if (typed) {
      const end = target.value.length
      target.value += typed
      target.dispatchEvent(new Event('input', { bubbles: true }))
      try { target.setSelectionRange(end + typed.length, end + typed.length) } catch {}
    }
    revealInScroller(target)
    nativeFocus.call(target, { preventScroll: true })
  }

  function startOpenRise() {
    if (opening) return
    if (reducedMotion.matches || root.classList.contains('keys')) {
      applyOpen()
      finishHandoff()
      return
    }
    // Start from the full viewport height and animate smoothly to the keyboard-open height so the
    // composer rises with the keyboard while staying above it, then hand focus to the real field.
    opening = true
    pin('--high', root.clientHeight)
    pin('--top', 0)
    pin('--covered', 0)
    root.classList.add('keys')
    void root.offsetHeight
    root.classList.add('keys-in')
    applyOpen()
    openTimer = setTimeout(() => {
      openTimer = 0
      applyOpen()
      finishHandoff()
    }, 155)
  }

  function fit() {
    raf = 0
    if (document.hidden) return
    const now = performance.now()
    if (now < until) raf = requestAnimationFrame(fit)
    if (sight.scale > 1.01) return
    fitSheet()
    const keys = openHeight()
    const focused = !!(pending || isField(document.activeElement) || document.activeElement === decoy)
    if (keys && focused) {
      clearTimeout(blurTimer)
      blurTimer = 0
      if (closeTimer) {
        clearTimeout(closeTimer)
        closeTimer = 0
        root.classList.remove('keys-out')
      }
      if (pending) {
        if (!opening) startOpenRise()
        else applyOpen()
      } else {
        applyOpen()
      }
      if (now >= until && !opening && scrollY && sight.offsetTop === 0) scrollTo(0, 0)
      return
    }
    if (pending) {
      if (now - openSince > 450) finishHandoff()
      return
    }
    if (root.classList.contains('keys') && !closeTimer && (!keys || !focused)) {
      beginClose()
    }
  }

  function follow(ms) {
    until = Math.max(until, performance.now() + ms)
    raf ||= requestAnimationFrame(fit)
  }

  function handoff(field) {
    clearTimeout(blurTimer)
    blurTimer = 0
    if (closeTimer) {
      clearTimeout(closeTimer)
      closeTimer = 0
      root.classList.remove('keys-out')
    }
    clearTimeout(openTimer)
    openTimer = 0
    opening = false
    root.classList.remove('keys-in')

    // Keep the proxy inside an open modal <dialog> so it is not inert.
    const host = field.closest?.('dialog[open]') || document.body
    if (decoy.parentElement !== host) host.append(decoy)

    pending = field
    openSince = performance.now()
    decoy.value = ''
    decoy.inputMode = field.inputMode || ''
    decoy.enterKeyHint = field.enterKeyHint || ''
    decoy.autocapitalize = field.autocapitalize || ''
    decoy.setAttribute('autocorrect', field.getAttribute('autocorrect') || 'on')
    nativeFocus.call(decoy, { preventScroll: true })
    follow(1500)
  }

  // Intercept programmatic focus() calls (such as "No" on an approval card or "Write to the lead")
  // so they also open the keyboard via the top proxy instead of letting WebKit scroll the page.
  HTMLElement.prototype.focus = function (options) {
    if (isField(this) && !root.classList.contains('keys') && !openHeight() && document.activeElement !== this) {
      handoff(this)
      return
    }
    return nativeFocus.call(this, options)
  }

  let startX = 0, startY = 0, moved = false
  addEventListener('touchstart', e => {
    moved = e.touches.length !== 1
    if (!moved) {
      startX = e.touches[0].clientX
      startY = e.touches[0].clientY
      const active = pending || (isField(document.activeElement) ? document.activeElement : null)
      if (active) {
        lastFieldBeforeTap = active
        lastFieldAt = performance.now()
      } else {
        lastFieldBeforeTap = null
      }
    }
  }, { passive: true })
  addEventListener('touchmove', e => {
    if (moved || e.touches.length !== 1) { moved = true; return }
    if (Math.hypot(e.touches[0].clientX - startX, e.touches[0].clientY - startY) > 10) moved = true
  }, { passive: true })
  addEventListener('touchend', e => {
    if (moved || !e.cancelable) return
    const field = e.target.closest?.(fieldSelector)
    if (!isField(field) || field === document.activeElement) return
    if (root.classList.contains('keys') && !closeTimer || openHeight() && !closeTimer) return
    e.preventDefault()
    handoff(field)
  }, { passive: false })

  for (const ev of ['resize', 'scroll']) sight.addEventListener(ev, () => follow(500))
  for (const ev of ['resize', 'orientationchange', 'pageshow', 'focus']) addEventListener(ev, () => follow(800))

  addEventListener('focusin', e => {
    if (e.target === decoy || isField(e.target)) {
      clearTimeout(blurTimer)
      blurTimer = 0
      follow(1200)
    }
  })

  addEventListener('focusout', e => {
    if (document.hidden) return
    if (e.target === decoy && pending) return
    if (e.target !== decoy && !isField(e.target)) return
    if (isField(e.target)) {
      lastBlurField = e.target
      lastBlurAt = performance.now()
      if (e.target.closest?.('dialog[open]')) sheetBlurAt = lastBlurAt
    }
    clearTimeout(blurTimer)
    blurTimer = setTimeout(() => {
      blurTimer = 0
      if (document.hidden || pending || isField(document.activeElement) || document.activeElement === decoy) return
      beginClose()
      fitSheet()
      follow(600)
    }, 0)
  })

  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) follow(1500)
  })
}
