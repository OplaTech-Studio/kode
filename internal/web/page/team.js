// The board of an agent team: what the board of the terminal shows, in its words. It is to look at.
// What the team should do else is said to its lead, in the conversation.
import { $, calm, clock, el, icon, pet, sheet, unheardOf, wide } from './ui.js'

const columns = [['waiting', 'Waiting'], ['working', 'Working'], ['blocked', 'Blocked'], ['done', 'Done']]
const poses = { working: 'typing', blocked: 'stuck' }

let shown = null // { id, board, cards, began } of the team on the screen
let parts = null // the elements that stay: the columns and their names

const time = at => new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false })
const ofGroup = group => (shown.board.tasks || []).filter(t => t.group === group)
const count = group => group === 'done' ? shown.board.done || 0 : ofGroup(group).length

// frame makes the parts of the pane that stay while the board changes.
function frame() {
  const names = columns.map(([group]) => el('button', { type: 'button', role: 'tab', id: 'tab-' + group, 'aria-controls': 'col-' + group, onclick: () => to(group) }))
  const lists = columns.map(([, name]) => el('div', { class: 'cards', role: 'list', 'aria-label': name }))
  const heads = columns.map(([, name]) => el('b', { text: name })), counts = columns.map(() => el('span', { class: 'num' }))
  parts = { names, lists, counts, none: columns.map(([group]) => el('p', { class: 'nothing', text: group === 'blocked' ? 'Nothing is blocked' : 'Nothing here' })), more: el('p', { class: 'nothing' }) }
  $('#tabs').replaceChildren(...names)
  $('#board').replaceChildren(...columns.map(([group, name], i) => el('section', { class: 'col', id: 'col-' + group, 'aria-label': name },
    el('h2', {}, heads[i], counts[i]), parts.none[i], lists[i], group === 'done' && parts.more)))
  $('#tabs').onkeydown = e => {
    const at = names.indexOf(document.activeElement), next = { ArrowRight: at + 1, ArrowLeft: at - 1, Home: 0, End: names.length - 1 }[e.key]
    if (at < 0 || !names[next]) return
    e.preventDefault()
    names[next].focus()
    to(columns[next][0])
  }
  $('#board').onscroll = () => { if (!wide.matches) choose(Math.round($('#board').scrollLeft / $('#board').clientWidth)) }
}

function choose(i) {
  parts.names.forEach((e, n) => {
    e.setAttribute('aria-selected', String(n === i))
    e.tabIndex = n === i ? 0 : -1
  })
  const row = $('#tabs'), mine = parts.names[i] // it shows when the names have no room side by side
  row.scrollLeft = Math.min(mine.offsetLeft - 12, Math.max(row.scrollLeft, mine.offsetLeft + mine.offsetWidth + 12 - row.clientWidth))
}

// to shows a column where there is room for one alone.
function to(group, how = calm.matches ? 'instant' : 'smooth') {
  const i = columns.findIndex(([name]) => name === group)
  choose(i)
  if (!wide.matches) $('#board').scrollTo({ left: i * $('#board').clientWidth, behavior: how })
}

// Side by side the columns begin with the first. Where one is alone it is that of the chosen name.
wide.addEventListener('change', () => {
  if (wide.matches) $('#board').scrollLeft = 0
  else if (parts) to(columns[parts.names.findIndex(e => e.tabIndex === 0)][0], 'instant')
})

// showTeam opens the board of session id, or none for null.
export function showTeam(id) {
  clearTimeout(shown?.slow)
  shown = id && { id, board: {}, cards: new Map(), began: false }
  if (!shown) return
  if (!parts) frame()
  parts.lists.forEach(e => e.replaceChildren())
  for (const what of ['#goal', '#kind', '#facts']) $(what).replaceChildren()
  $('#team').classList.add('unknown')
  $('#goal').textContent = 'Agent team'
  const nobody = () => {
    if ($('#team .lost').textContent) shown.slow = setTimeout(nobody, 2000) // the computer does not answer, so nothing is known
    else $('#facts').replaceChildren(el('p', { class: 'sub', role: 'status', text: 'No team is known in this conversation. The button above opens it.' }))
  }
  shown.slow = setTimeout(nobody, 6000) // by then it is known whether the computer answers
}

// takeBoard brings the board up to date. news has the parts that are others now, null for one that
// is gone. What the user reads stays in its place.
export function takeBoard({ session, board: news }, place) {
  if (!shown || session !== shown.id) return
  const before = new Map((shown.board.tasks || []).map(t => [t.id, t.group]))
  shown.board = { ...shown.board, ...news }
  const moved = (shown.board.tasks || []).some(t => before.get(t.id) && before.get(t.id) !== t.group)
  const go = () => { if (shown?.id === session) draw(place) }
  if (moved && !calm.matches && !document.hidden && document.startViewTransition && !$('#sheet').open) document.startViewTransition(go).ready.catch(() => {}) // the next news may come before it has begun
  else go()
}

const soFar = t => t.all ? `${t.done || 0} of ${t.all} done` : 'planning'
const put = (e, text) => { if (e.textContent !== text) e.textContent = text }

function draw(place) {
  const { board, cards } = shown
  clearTimeout(shown.slow)
  $('#team').classList.remove('unknown')
  put($('#goal'), board.goal || 'Agent team')
  $('#goal').title = board.goal || ''
  put($('#kind'), [board.kind, place].filter(Boolean).join(' · '))
  facts(board)
  const keys = new Set()
  columns.forEach(([group], i) => {
    const mine = ofGroup(group).map(t => {
      keys.add(t.id)
      return card(t)
    })
    const list = parts.lists[i]
    if (mine.length !== list.children.length || mine.some((e, n) => list.children[n] !== e)) {
      const focused = document.activeElement
      list.replaceChildren(...mine)
      if (list.contains(focused)) focused.focus({ preventScroll: true })
    }
    parts.none[i].hidden = mine.length > 0
    put(parts.counts[i], String(count(group)))
    put(parts.names[i], `${columns[i][1]} ${count(group)}`)
  })
  parts.more.hidden = !board.more
  parts.more.textContent = `and ${board.more} more`
  for (const id of cards.keys()) if (!keys.has(id)) cards.delete(id)
  if (!shown.began) to(['blocked', 'working', 'waiting', 'done'].find(group => count(group)) || 'working', 'instant')
  shown.began = true
}

// facts are the lines above the columns: how far the team is, what it took, and who is at what.
function facts(b) {
  const now = JSON.stringify([b.done, b.all, b.blocked, b.facts, b.notice, b.team, b.tasks?.map(t => [t.id, t.owner, t.group])])
  if (shown.facts === now) return
  shown.facts = now
  const part = n => (b.all ? n / b.all * 100 : 0) + '%', done = el('i'), stuck = el('i')
  done.style.width = part(b.done || 0)
  stuck.style.width = part(b.blocked || 0)
  const left = $('.who', $('#facts'))?.scrollLeft || 0
  const who = el('div', { class: 'who', role: 'list', 'aria-label': 'Agents', tabindex: 0 }, ...(b.team || []).map(m => el('span', { role: 'listitem', class: m.pose === 'error' ? 'bad' : '' }, pet(m.look, m.pose), ` ${m.name} · ${atWhat(b, m)}`)))
  $('#facts').replaceChildren(el('div', { class: 'bar-of', role: 'img', 'aria-label': `${soFar(b)}, ${b.blocked || 0} blocked` }, done, stuck),
    el('p', { class: 'foot num' }, el('b', { text: soFar(b) }), ...(b.facts || []).map(text => el('span', { text }))),
    ...b.notice ? [el('p', { class: b.over ? 'sub' : 'wants', text: b.notice })] : [], ...b.team ? [who] : [])
  who.scrollLeft = left
}

// atWhat is the task of an agent, or the state that the terminal says. One that is stuck in a task
// may have gone on with another.
function atWhat(b, m) {
  const mine = (b.tasks || []).flatMap(t => [...(t.parts || []).map(p => ({ ...p, id: t.id + '.' + p.id })), t]).filter(t => t.owner === m.name)
  const now = mine.find(t => t.group === 'working') || mine.find(t => t.group === 'blocked')
  if (now && m.state !== 'ended') return '#' + now.id
  return m.rests ? 'free' : m.state
}

// does is what the agent of a task at work is at.
const does = t => t.group === 'working' && shown.board.team?.find(m => m.name === t.owner && !m.rests)?.state || ''

function card(t) {
  const old = shown.cards.get(t.id), why = t.note || does(t), look = shown.board.team?.find(m => m.name === t.owner)?.look
  const now = JSON.stringify([t, why, look])
  if (old?.now === now) return old.e
  const e = old?.e || el('div', { role: 'listitem' }, el('button', { type: 'button', class: 'card', onclick: () => open(t.id) }))
  const pose = poses[t.group], face = e.firstChild
  face.className = 'card ' + t.group
  face.replaceChildren(el('span', { class: 'foot', text: '#' + t.id }), el('b', { text: t.title }), ...why ? [el('span', { class: 'why', text: why })] : [],
    ...t.stages ? [el('span', { class: 'dots', role: 'img', 'aria-label': t.stages.map(s => s.says).join(', ') }, ...t.stages.map(s => el('i', { class: s.state, title: s.says })))] : [],
    ...t.owner || t.group === 'done' ? [el('span', { class: 'own' }, el('span', { class: 'by', text: t.owner || '' }), t.group === 'done' ? icon('yes') : pose && look !== undefined && pet(look, pose))] : [])
  e.style.viewTransitionName = 'card-' + t.id.replace(/[^\w-]/g, '_')
  shown.cards.set(t.id, { e, now })
  return e
}

// open shows all there is to know of a task, and what its agent has done last.
function open(id) {
  const t = shown.board.tasks?.find(t => t.id === id), lead = shown.id
  if (!t) return
  const mine = new Set([t.owner, ...(t.parts || []).map(p => p.owner)].filter(Boolean)), asks = e => t.note && e.text?.includes(t.note) // which stands above
  const log = (shown.board.log || []).filter(e => mine.has(e.from) && !(e.to && asks(e)) || mine.has(e.to)).slice(-6)
  const asked = t.group === 'blocked' && t.note // of the user, so it comes first
  const state = [columns.find(([group]) => group === t.group)[1], t.owner, !asked && (t.note || does(t))].filter(Boolean).join(', ')
  const said = ['owner: ' + t.owner, 'note: ' + t.note, t.note?.replace('after', 'after:'), t.title] // the line above has them
  const about = (t.detail || '').split('\n').filter(line => !said.includes(line)).join('\n')
  const d = sheet(`#${t.id} ${t.title}`, asked && el('p', { class: 'asked', text: asked }), el('p', { class: 'sub', text: state }), ...about ? [el('p', { class: 'about', text: about })] : [],
    ...t.stages ? [el('div', { class: 'items stages' }, ...t.stages.map(s => el('div', {}, el('span', { class: 'dots', 'aria-hidden': 'true' }, el('i', { class: s.state })), el('span', { text: s.says }))))] : [],
    ...t.parts ? [el('div', { class: 'items' }, ...t.parts.map(p => el('div', {}, el('span', { text: `${p.id} ${p.title}` }, el('span', { class: 'foot', text: [columns.find(([group]) => group === p.group)[1], p.owner].filter(Boolean).join(', ') })))))] : [],
    ...log.length ? [el('div', { class: 'items' }, ...log.map(e => el('div', {}, el('span', { text: `${time(e.at)} ${[e.to && 'to ' + e.to, e.tag].filter(Boolean).join(', ')}` }, el('span', { class: 'foot', text: asks(e) ? '' : e.text || '' })))))] : [],
    el('p', { class: 'sub', text: asked ? `Answer in the conversation. The lead passes it on${t.owner ? ' to ' + t.owner : ''}.` : 'To change what this agent does, write to the lead in the conversation.' }),
    el('button', { type: 'button', class: 'btn btn-primary main', text: 'Write to the lead', onclick: () => { d.close(); toLead(lead, `Task #${t.id}, ${t.title}:\n`) } }))
}

// toLead opens the conversation with the lead, where about stands in the field when that is empty.
// It all happens within the tap, without which a phone opens no keyboard.
function toLead(lead, about) {
  const draft = 'draft:' + lead
  if (!localStorage.getItem(draft)?.trim()) localStorage.setItem(draft, about)
  history.pushState(null, '', '#chat/' + encodeURIComponent(lead))
  dispatchEvent(new HashChangeEvent('hashchange'))
  const field = $('#text')
  field?.focus({ preventScroll: true })
  field?.setSelectionRange(field.value.length, field.value.length)
}

const atWork = (n, who = '') => `${n}${who} ${unheardOf() ? n === 1 ? 'was ' : 'were ' : ''}at work`

// teamRow is a team at work in the list of the sessions.
export function teamRow(r, e) {
  const t = r.team
  e ||= { a: el('a', { class: 'row session-row teamrow', href: '#team/' + encodeURIComponent(r.id) }), now: '' }
  const now = JSON.stringify([t, unheardOf()])
  if (e.now === now) return e
  e.now = now
  const wants = t.blocked ? `${t.blocked} blocked · ${soFar(t)}` : t.notice && `Paused · ${soFar(t)}`
  const off = unheardOf()
  e.a.title = t.goal
  e.a.dataset.state = wants ? 'stuck' : t.working ? 'works' : 'done'
  e.a.replaceChildren(
    el('span', { class: 'session-row-main' },
      el('span', { class: 'session-row-title cut', text: t.goal }),
      el('span', { class: 'session-row-sub cut' },
        !wants && t.working && !off && el('span', { class: 'pulse-dot', 'aria-hidden': 'true' }),
        el('span', { class: 'cut', text: wants || `${atWork(t.working || 0)} · ${soFar(t)}` }))),
    el('span', { class: 'session-row-right' },
      (t.looks?.length || t.others) && el('span', { class: 'crew', 'aria-hidden': 'true' }, ...(t.looks || []).map(look => pet(look, 'idle')), t.others && el('span', { class: 'foot num', text: '+' + t.others })),
      el('span', { class: 'session-row-chevron' }, icon('chevron', 'ic-sm'))))
  return e
}

// beside is the line over a conversation that leads to its team, or to the agents that work beside it.
export function beside(status, id) {
  const e = $('#beside'), agents = status.agents || [], n = agents.filter(a => a.works).length
  const text = n ? atWork(n, n === 1 ? ' agent' : ' agents') : status.team || ''
  e.hidden = !text
  if (e.textContent !== text) e.replaceChildren(el('span', { class: 'cut', text }), icon('next'))
  e.onclick = () => { if (n) openAgents(); else location.hash = 'team/' + encodeURIComponent(id) }
  latest = agents
  if (list?.isConnected && $('#sheet').open) fill()
}
setInterval(() => { if (list?.isConnected) list.querySelectorAll('.when').forEach((e, i) => put(e, since(latest[i]))) }, 1000)

let latest = [], list = null

const took = ms => ms < 6e4 ? Math.round(ms / 1000) + 's' : ms < 36e5 ? Math.floor(ms / 6e4) + 'm' : `${Math.floor(ms / 36e5)}h ${Math.floor(ms / 6e4) % 60}m`

const since = a => took(a.works ? clock() - a.began : a.took || 0)

function openAgents() {
  list = el('div', { class: 'items' })
  fill()
  sheet('Agents', list)
}

const fill = () => list.replaceChildren(...latest.map(a => el('div', {}, a.works ? el('i', { class: 'spin', 'aria-hidden': 'true' }) : icon('yes'), el('span', { text: a.name }, el('span', { class: 'foot', text: a.title || '' }), el('span', { class: 'foot', text: a.does })),
  el('span', { class: 'foot num when', text: since(a) }))))
