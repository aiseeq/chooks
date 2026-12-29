// Ответ с текстом, который пользователь отправит людям сам: под ним стоит
// рамка «черновик, на проверке», после проверки она меняется. На остальных
// ответах рамки нет. Черновик узнаёт chooks answer-marks, тот же признак, что у
// Stop-хука claim-stop.
//
// Рамку меняют двое. claim-stop сверяет только факты, поэтому делает её лишь
// красной; его исход мод читает из журнала chooks. Полную проверку ведёт свежий
// агент, её итог агент пишет в одном из следующих ответов пометкой с адресатом и
// строкой «Проверил: <id>» под ней:
//   ПРОВЕРЕНО БЕЗ ПРАВОК — рамка черновика зеленеет на месте, текст не повторяется;
//   ТЕКСТ ПРОВЕРЕН — исправленный текст ниже: прежняя рамка красная, у нового зелёная;
//   ЧЕРНОВИК СНЯТ — отправлять не надо: рамка красная.
// На возврат ответа агент пишет одну строку «ПОДТВЕРДИЛОСЬ: …»: проверенные тексты
// возвращённого ответа в силе, и его рамка зеленеет. Номера проверок стоят в нём же.
// Рамку, ушедшую за верх экрана, терминал не перерисовывает, поэтому итог стоит и
// строкой с адресатом под тем ответом, который его принёс.
// Зелёная бывает только после прошедшей сверки фактов. Строка «Проверил: <id>» без
// пометки рамку не меняет: с ней пишут и «не отправляй».
//
// classic.Stop мод не оборачивает: пока обёртка ждёт хуки, Claude Code не пишет
// ответ в транскрипт, и claim-stop его там не находит. Конец проверки виден по
// turn.complete, а возврат ответа — по следующему запросу того же хода.

const CHOOKS = 'chooks'
const TIMEOUT_MS = 5000
// Сколько пометок держать у одного текста (одинаковые ответы) и сколько
// черновиков ждут свежего агента
const MARKS_KEPT = 8
const WAITING_KEPT = 64

// Исходы claim-stop, при которых факты сверены; у сбоя исход failed
const COMPARED = ['passed', 'nofact', 'marked']

// Подпись рамки, когда адресат в пометке не назван или её записал прежний мод
const NAMELESS = 'текст для людей'

const LOOK = {
  checking: { label: 'ЧЕРНОВИК === НА ПРОВЕРКЕ', color: 'yellow' },
  comparing: { label: 'ТЕКСТ ПРОВЕРЕН === СВЕРЯЮ ФАКТЫ', color: 'yellow' },
  passed: { label: 'ПРОВЕРЕНО', color: 'green' },
  unnumbered: { label: 'НЕТ НОМЕРА ПРОВЕРКИ, ТЕКСТ СЧИТАЙ ЧЕРНОВИКОМ', color: 'yellow' },
  resumed: { label: 'ОТВЕТ ВОЗВРАЩЁН НА ДОРАБОТКУ, ИТОГ НИЖЕ', color: 'yellow' },
  unread: { label: 'ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН', color: 'yellow' },
  replaced: { label: 'ВОЗВРАЩЁН, ИТОГ НИЖЕ', color: 'red' },
  stale: { label: 'ЕСТЬ НОВАЯ ВЕРСИЯ, СМОТРИ НИЖЕ', color: 'yellow' },
  returned: { label: 'НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН, ИТОГ НИЖЕ', color: 'red' },
  unchecked: { label: 'НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', color: 'red' },
  aborted: { label: 'НЕ ПРОВЕРЕНО, ХОД ПРЕРВАН', color: 'yellow' },
  prior: { label: 'ПРЕЖНИЙ ТЕКСТ ПРОВЕРЕН', color: 'green' },
  unmatched: { label: 'ТЕКСТ С ЭТИМ АДРЕСАТОМ НЕ НАЙДЕН', color: 'yellow' },
}

const norm = (text) => (text ?? '').split(/\s+/).filter(Boolean).join(' ')

// Ключ пометки — текст ответа: Stop не знает id сообщения
export function keyOf(text) {
  let h1 = 0xdeadbeef
  let h2 = 0x41c6ce57
  for (const ch of norm(text)) {
    const c = ch.codePointAt(0)
    h1 = Math.imul(h1 ^ c, 2654435761)
    h2 = Math.imul(h2 ^ c, 1597334677)
  }
  return [h1, h2].map((h) => (h >>> 0).toString(16).padStart(8, '0')).join('')
}

const shortName = (to) => norm(to).slice(0, 60)

const clock = (ms) => {
  const d = new Date(ms)
  return [d.getHours(), d.getMinutes()].map((n) => String(n).padStart(2, '0')).join(':')
}

// Ответ chooks на команду args; undefined — не получен
async function ask($, args) {
  try {
    const run = await $.process.run([CHOOKS, ...args], { timeoutMs: TIMEOUT_MS })
    if (run.exitCode === 0) return JSON.parse(run.stdout)
    $.ui.log(args[0] + ' failed: ' + run.stderr, { to: 'debug' })
  } catch (err) {
    $.ui.log(args[0] + ' failed: ' + err, { to: 'debug' })
  }
  return undefined
}

// Процесс запускается, только когда слова пометок в ответе есть
async function marksOf($, answer) {
  if (!['НА ПРОВЕРКЕ', 'ТЕКСТ ПРОВЕРЕН', 'БЕЗ ПРАВОК', 'Проверил:', 'ПОДТВЕРДИЛОСЬ'].some((s) => answer.includes(s))) return {}
  return (await ask($, ['answer-marks', '--', answer])) ?? {}
}

// Красная пометка по исходу claim-stop; undefined — рамка ждёт свежего агента
export function redOf(verdict) {
  if (verdict?.kind !== 'returned' && verdict?.kind !== 'unchecked') return undefined
  return { kind: verdict.kind, note: norm(verdict.note).slice(0, 120) }
}

const nameOf = (to) => norm((to ?? '').toLowerCase().replaceAll('ё', 'е').replace(/[^\p{L}\p{N}]+/gu, ' '))

// Адресат без уточнения: «Маша** (версия 2)» и «Маша, личный чат» — «Маша»
const baseOf = (to) => nameOf((to ?? '').split(/\*\*|[(,]/)[0])

// Уточнение бывает только у одной из пометок; два разных — разные тексты
function isSame(a, b) {
  if (nameOf(a) === nameOf(b)) return nameOf(a) !== ''
  return baseOf(a) !== '' && baseOf(a) === baseOf(b) && [a, b].some((to) => nameOf(to) === baseOf(to))
}

// Раздаёт итоги агента черновикам: result у черновика — вид пометки. Итог
// относится к своему адресату; адресата нет у итога или у черновика — только
// когда ждёт один черновик и пришёл один такой итог. waiting меняется на месте,
// draft у итога — черновик, которому он достался
export function resolve(waiting, results) {
  const pending = () => waiting.flatMap((w) => w.drafts).filter((d) => d.result === undefined)
  // Снят в том же ответе — снят, что бы ни говорил итог
  const byWeight = [...results].sort((a, b) => (b.kind === 'dropped') - (a.kind === 'dropped'))
  const rest = byWeight.filter((r) => {
    // Подошёл нескольким по имени без уточнения — чей он, не узнать
    const alike = pending().filter((d) => isSame(d.to, r.to))
    const own = alike.findLast((d) => nameOf(d.to) === nameOf(r.to)) ?? (alike.length === 1 ? alike[0] : undefined)
    if (own) {
      own.result = r.kind
      r.draft = own
    }
    return !own
  })
  const [only, ...others] = pending()
  if (only && others.length === 0 && rest.length === 1 && !(nameOf(only.to) && nameOf(rest[0].to))) {
    only.result = rest[0].kind
    rest[0].draft = only
  }
}

// «ПОДТВЕРДИЛОСЬ» относится к ответу прямо перед ним, last, если его вернули в том же
// ходе turn, и к тем его текстам, что с номером проверки. named — пометки этого же
// ответа: у названного в них адресата свой итог, а без адресата это может быть тот же
// текст. Отдаёт подтверждённые тексты
export function confirm(waiting, turn, last, named) {
  const returned = last?.startsWith(turn + ':') ? waiting.find((w) => w.step === last) : undefined
  const mayBe = (m, d) => nameOf(m.to) === '' || nameOf(d.to) === '' || isSame(m.to, d.to)
  const drafts = (returned?.drafts ?? []).filter((d) => d.isNumbered && d.result === undefined && !named.some((m) => mayBe(m, d)))
  for (const d of drafts) d.result = 'clean'
  return drafts
}

// Рамка ответа по итогам его черновиков; undefined — прежняя. Рамка у ответа одна:
// зелёная — когда без правок прошли все. Возврат claim-stop агент видел, и итог
// после него — ответ на возврат. О факте, который остался непроверенным и после
// возврата (unchecked), агенту не сообщают: такую красную итог не меняет
export function frameOf(drafts, { kind, facts }) {
  if (kind === 'passed') return undefined
  const has = (...results) => drafts.some((d) => results.includes(d.result))
  if (kind === 'returned') return drafts.length > 0 && drafts.every((d) => d.result === 'clean') ? 'passed' : undefined
  if (LOOK[kind]?.color === 'red') return undefined
  if (has('fixed', 'dropped')) return 'replaced'
  if (has('stale')) return 'stale'
  if (drafts.length === 0 || has(undefined) || kind === 'aborted') return undefined
  return facts ? 'passed' : 'unread'
}

// Что показать у итога «без правок» о черновике d ответа с пометкой own
function shownOf(d, own) {
  const { kind, note } = (d.line && own.lines?.find((l) => l.isOwn && l.to === d.to)) || own
  const next = frameOf([d], { kind, facts: own.facts })
  return next ? { kind: next, note: '' } : { kind, note: note ?? '' }
}

// Одна строка на все подтверждённые тексты с одним итогом: последним на экране стоит
// этот ответ, и список под ним вытеснил бы прежний
function joined(lines) {
  const out = []
  for (const l of lines) {
    const same = out.find((o) => o.kind === l.kind && o.note === l.note)
    if (same) same.names.push(shortName(l.to))
    else out.push({ ...l, names: [shortName(l.to)] })
  }
  return out.map(({ names, ...l }) => ({ ...l, to: names.filter(Boolean).join(', ') || NAMELESS, isJoined: true }))
}

export function withMark(marks, mark) {
  return [...(marks ?? []).filter((m) => m.step !== mark.step), mark].slice(-MARKS_KEPT)
}

const isMainAnswer = (e, result) => e.agentId === undefined && result.toolUses.length === 0 && norm(result.answer) !== ''

// Функции с $ объявлены на верхнем уровне: в другие Claude Code передать его не даёт

// Сорванная запись повторяется один раз. Адрес состояния Claude Code велит
// писать в самом вызове $.state, поэтому сюда приходит готовый вызов
async function twice(write) {
  try {
    return await write()
  } catch {
    return write()
  }
}

// fresh — пометки, записанные раньше в том же событии: $.state.get внутри одного
// события своих записей не видит
async function read($, { id, step }, fresh) {
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'frame', id })
  const marks = fresh.get(id) ?? value
  return { marks, own: marks?.find((m) => m.step === step) }
}

async function put($, { id, step }, mark, fresh) {
  const at = clock(await $.clock.now())
  const { marks: before, own } = await read($, { id, step }, fresh)
  const marks = withMark(before, { step, at, note: '', lines: own?.lines, ...mark })
  await twice(() => $.state.set({ plugin: 'answer-draft', key: 'frame', id }, marks))
  fresh.set(id, marks)
}

// Ожидающие итога: { id, step, drafts }, у черновика line — его итог показывает не
// рамка ответа, а строка с адресатом. fresh — как у read
async function readWaiting($, fresh) {
  if (fresh.has('waiting')) return fresh.get('waiting')
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'waiting' })
  return value ?? []
}

// Строка с адресатом: { to, at, kind, note, isOwn }, isOwn — о проверенном тексте этого
// же ответа, она меняется; строка об итоге прежнему тексту пишется один раз.
//
// Последний итог каждого адресата, { to, kind, note }: агент повторяет его, когда
// пользователь прежнего не увидел
async function readDone($, fresh) {
  if (fresh.has('done')) return fresh.get('done')
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'done' })
  return value ?? []
}

// texts — тексты тех же адресатов прежний итог отменяют; news — новые итоги
async function putDone($, texts, news, fresh) {
  const before = await readDone($, fresh)
  const kept = before.filter((d) => ![...texts, ...news].some((t) => isSame(t.to, d.to)))
  if (kept.length === before.length && news.length === 0) return
  const done = [...kept, ...news.filter((n) => nameOf(n.to))].slice(-WAITING_KEPT)
  await twice(() => $.state.set({ plugin: 'answer-draft', key: 'done' }, done))
  fresh.set('done', done)
}

async function putWaiting($, list, fresh) {
  const waiting = list.slice(-WAITING_KEPT)
  await twice(() => $.state.set({ plugin: 'answer-draft', key: 'waiting' }, waiting))
  fresh.set('waiting', waiting)
}

// Ответ, чья остановка не кончилась: { id, step, since, then, ready, isMixed }, ready —
// тексты «ТЕКСТ ПРОВЕРЕН» в нём, then — пометка, если claim-stop не нашёл
// непроверенного факта, isMixed — рядом новый черновик: рамка его, а у проверенных
// текстов строки. Лежит в состоянии, а не
// в переменной: перезагрузка мода его не теряет. Забывается только после записи
// пометки, сорванную запись повторит следующее событие. Версия не даёт
// запоздавшему событию стереть уже следующий ответ.
//
// isEnd — конец хода turnId; без него это новый запрос к модели
async function settle($, { turnId, isEnd = false, isAborted = false }, fresh) {
  try {
    const { value: open, version } = await $.state.get({ plugin: 'answer-draft', key: 'open' })
    if (!open) return
    const isOwn = open.step.startsWith(turnId + ':')
    if (isEnd && !isOwn) return
    const query = ['claim-verdict', '--session', await $.session.id(), '--since-ms', String(open.since)]
    const verdict = (await ask($, query)) ?? (await ask($, query))
    const isCompared = COMPARED.includes(verdict?.kind)
    const calm = { isCompared, isOver: isEnd || !isOwn || verdict?.late, isAborted }
    const mark = redOf(verdict) ?? calmOf(open, calm)
    const { own } = await read($, open, fresh)
    const ready = open.ready ?? []
    // Проверенный текст рядом с черновиком: рамка ответа ждёт свежего агента, а он — нет
    const text = open.isMixed ? (redOf(verdict) ?? calmOf({ then: 'passed' }, calm)) : mark
    const at = clock(await $.clock.now())
    const lines = open.isMixed ? own?.lines?.map((l) => (l.isOwn && ready.some((r) => r.to === l.to) ? { ...l, at, note: '', ...text } : l)) : own?.lines
    // Черновик ждёт свежего агента, а прошла ли сверка фактов, понадобится его итогу
    await put($, open, { ...(mark ?? own), to: own?.to, facts: isCompared, lines }, fresh)
    if (ready.length > 0) {
      const waiting = await readWaiting($, fresh)
      const isWaiting = text.kind !== 'passed'
      // Проверенный текст вернули: он, как черновик, ждёт подтверждения
      const drafts = [
        ...(waiting.find((w) => w.step === open.step)?.drafts ?? []).filter((d) => !ready.some((r) => r.to === d.to)),
        ...(isWaiting ? ready.map(({ to, isNumbered }) => ({ to, isNumbered, line: open.isMixed })) : []),
      ]
      const others = waiting.filter((w) => w.step !== open.step)
      await putWaiting($, drafts.length > 0 ? [...others, { id: open.id, step: open.step, drafts }] : others, fresh)
      if (!isWaiting) await putDone($, [], ready.map(({ to }) => ({ to, kind: 'passed', note: '' })), fresh)
    }
    // Исход не прочитан: его спросит ещё раз следующий запрос
    const rest = isEnd && verdict === undefined && !isAborted ? open : null
    await twice(() => $.state.set({ plugin: 'answer-draft', key: 'open' }, rest, { ifVersion: version }))
  } catch (err) {
    $.ui.log('mark not settled: ' + err, { to: 'debug' })
  }
}

// Пометка ответа, в котором claim-stop ничего не нашёл; undefined — прежняя.
// Зелёная — только когда ход ответа кончился и сверка прошла: сбой судьи и
// пропавшая запись её не дают. Ход пошёл дальше — ответ вернул какой-то Stop-хук;
// late — вернул сам claim-stop из-за времени рядом с текстом, к тексту претензий нет. Новый ход бывает раньше, чем обработан конец
// прежнего, и ставит ту же пометку
function calmOf({ then }, { isCompared, isOver, isAborted }) {
  if (isAborted) return { kind: 'aborted' }
  if (then !== 'passed') return then ? { kind: then } : undefined
  if (!isOver) return { kind: 'resumed' }
  return { kind: isCompared ? 'passed' : 'unread' }
}

// Запись о последнем ответе сорвалась: в состоянии остался прежний, и он не последний
let isLastLost = false

// Запрос, чей ответ в сессии последний: к нему относится «ПОДТВЕРДИЛОСЬ». undefined — неизвестен
async function readLast($) {
  if (isLastLost) return undefined
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'last' })
  return value ?? undefined
}

async function putLast($, step) {
  try {
    await twice(() => $.state.set({ plugin: 'answer-draft', key: 'last' }, step))
    isLastLost = false
  } catch (err) {
    isLastLost = true
    $.ui.log('last answer not stored: ' + err, { to: 'debug' })
  }
}

// Ответ готов, Stop-хуки ещё не запускались. Итоги агента относятся к прежним
// черновикам, новый черновик этого же ответа ждёт своего
async function mark($, answer, step, fresh) {
  // Прежний chooks marks не отдаёт: черновик ждёт без адресата, итоги не видны
  const { draft, verified, checked, marks = draft ? [{ kind: 'draft', to: '' }] : [] } = await marksOf($, answer)
  const isConfirmed = marks.some((m) => m.kind === 'confirmed')
  const results = marks.filter((m) => m.kind !== 'draft' && m.kind !== 'confirmed' && m.checked)
  const bare = marks.filter((m) => m.kind === 'clean' && !m.checked)
  if (!draft && !verified && !isConfirmed && results.length + bare.length === 0) return
  try {
    const prior = structuredClone(await readWaiting($, fresh))
    // Записи прежнего мода составом черновиков не богаты
    for (const w of prior) w.drafts ??= [{ to: '' }]
    resolve(prior, results)
    const confirmed = isConfirmed ? confirm(prior, step.slice(0, step.lastIndexOf(':')), await readLast($), marks.filter((m) => m.kind !== 'confirmed')) : []
    const drafts = marks.filter((m) => m.kind === 'draft').map(({ to }) => ({ to }))
    // Новый текст тому же адресату: прежнему итога уже не будет
    for (const d of prior.flatMap((w) => w.drafts)) if (d.result === undefined && drafts.some((n) => isSame(n.to, d.to))) d.result = 'stale'
    const at = clock(await $.clock.now())
    let waiting = []
    for (const w of prior) {
      let isWritten = true
      try {
        const { own } = await read($, w, fresh)
        for (const d of w.drafts) d.shown = own && shownOf(d, own)
        const kind = own && frameOf(w.drafts.filter((d) => !d.line), own)
        const lines = own?.lines?.map((l) => {
          const d = l.isOwn && w.drafts.find((d) => d.line && d.result && d.to === l.to)
          return d && d.shown.kind !== l.kind ? { ...l, at, ...d.shown } : l
        })
        const isMoved = lines?.some((l, i) => l !== own.lines[i])
        if (kind && kind !== own.kind) await put($, w, { kind, to: own.to, facts: own.facts, lines }, fresh)
        else if (isMoved) await put($, w, { ...own, lines }, fresh)
      } catch (err) {
        $.ui.log('draft result not shown: ' + err, { to: 'debug' })
        isWritten = false
      }
      if (!isWritten || w.drafts.some((d) => d.result === undefined)) waiting.push({ ...w, drafts: w.drafts.map(({ shown, ...d }) => d) })
    }
    const done = await readDone($, fresh)
    const isPending = (to) => waiting.some((w) => w.drafts.some((d) => d.result === undefined && isSame(d.to, to)))
    const said = results.filter((r) => r.kind === 'clean').map(({ to, draft: d }) => {
      const known = d ? d.shown : isPending(to) ? undefined : done.findLast((n) => isSame(n.to, to))
      return { to: d?.to || to, at, kind: known?.kind ?? 'unmatched', note: known?.note ?? '' }
    })
    const ready = marks.filter((m) => m.kind === 'fixed' && (!draft || m.checked)).map(({ to, checked }) => ({ to, isNumbered: checked }))
    const beside = draft ? marks.filter((m) => m.kind === 'fixed').map((m) => ({ to: m.to, at, kind: m.checked ? 'comparing' : 'unnumbered', note: '', isOwn: true })) : []
    // Рядом с новым текстом тому же адресату «ПРОВЕРЕНО» читалось бы о новом
    const has = (l, ...kinds) => marks.some((m) => kinds.includes(m.kind) && isSame(m.to, l.to))
    const news = said.filter((l) => !has(l, 'dropped')).map((l) => (l.kind === 'passed' && has(l, 'draft', 'fixed') ? { ...l, kind: 'prior' } : l))
    const upheld = confirmed.map((d) => ({ to: d.to, at, kind: d.shown?.kind ?? 'unmatched', note: d.shown?.note ?? '' }))
    const lines = [...news, ...joined(upheld), ...bare.map(({ to }) => ({ to, at, kind: 'unnumbered', note: '' })), ...beside]
    await putDone($, marks.filter((m) => m.kind !== 'clean'), [...news, ...upheld].filter((l) => l.kind !== 'unmatched' && l.kind !== 'prior').map(({ to, kind, note }) => ({ to, kind, note })), fresh)
    const own = { id: keyOf(answer), step }
    if (draft || verified) {
      // Рамка у ответа одна: с новым черновиком рядом она его
      const isNumbered = checked && marks.every((m) => m.kind !== 'fixed' || m.checked)
      const then = draft ? undefined : isNumbered ? 'passed' : 'unnumbered'
      const since = await $.clock.now()
      await twice(() => $.state.set({ plugin: 'answer-draft', key: 'open' }, { ...own, since, then, ready, isMixed: draft }))
      // Ниже бывает ответ, который никто не проверял: без адресата «ПРОВЕРЕНО» читалось бы о нём
      const names = marks.filter((m) => m.kind === (draft ? 'draft' : 'fixed') && m.to).map((m) => shortName(m.to))
      const to = [...new Set(names)].join(', ')
      await put($, own, { kind: draft ? 'checking' : 'comparing', to, lines }, fresh)
      if (draft) waiting = [...waiting, { ...own, drafts }]
    } else if (lines.length > 0) await put($, own, { lines }, fresh)
    await putWaiting($, waiting, fresh)
  } catch (err) {
    // Рамка не важнее ответа: сбой записи ход не срывает
    $.ui.log('answer not marked: ' + err, { to: 'debug' })
  }
}

export function register(on) {
  // Идущий запрос к модели в главном цикле. Одинаковые тексты различает он:
  // сообщение помнит, при каком запросе его нарисовали впервые, и берёт только
  // пометку своего запроса. После перезагрузки мода запрос неизвестен: пометка
  // берётся, только если она у текста одна, и дальше не меняется на чужую.
  // seen — запросы после загрузки мода: единственная пометка не из них — у ответа,
  // нарисованного ещё до неё
  let step
  const seen = new Set()
  const firstDrawn = new Map()

  on('turn.step', async function* ($, e, next) {
    const fresh = new Map()
    if (e.agentId === undefined) {
      await settle($, { turnId: e.turnId }, fresh)
      step = e.turnId + ':' + e.index
      seen.add(step)
    }
    const result = yield* next(e)
    if (isMainAnswer(e, result)) {
      const own = e.turnId + ':' + e.index
      await mark($, result.answer, own, fresh)
      await putLast($, own)
    }
    return result
  })

  on('turn.complete', async ($, e, next) => {
    if (e.agentId === undefined) await settle($, { turnId: e.turnId, isEnd: true, isAborted: e.isAborted }, new Map())
    return next(e)
  })

  on('ui.render', { component: 'AssistantMessage' }, async ($, e, next) => {
    const { value } = await $.state.get({ plugin: 'answer-draft', key: 'frame', id: keyOf(e.props.text) })
    if (!firstDrawn.has(e.requestId)) firstDrawn.set(e.requestId, step ?? (value?.length === 1 ? value[0].step : null))
    const drawn = await next(e)
    const own = firstDrawn.get(e.requestId)
    const mark = value?.find((m) => m.step === own) ?? (value?.length === 1 && !seen.has(value[0].step) ? value[0] : undefined)
    const look = LOOK[mark?.kind]
    const lines = (mark?.lines ?? []).filter((l) => LOOK[l.kind])
    if (look === undefined && lines.length === 0) return drawn
    const { Box, Text } = $.ui.resolve(e)
    const row = ({ kind, at, note, to }) => {
      const line = '=== ' + LOOK[kind].label + (to ? ': ' + to : '') + ' === ' + at + ' ===' + (note ? ' «' + note + '»' : '')
      return Text({ color: LOOK[kind].color, bold: kind === 'checking' || kind === 'comparing', wrap: 'truncate-end', children: [line] })
    }
    // Только под текстом: он уже нарисован, и строка над ним сдвинула бы его. Верх
    // длинного текста за экраном не перерисовывается, строка на границе вышла бы дважды
    // или пропала. По той же причине высота рамки постоянна: строка ответа и по
    // строке на итог, все сразу
    return Box({ flexDirection: 'column', children: [drawn, ...(look ? [row({ ...mark, to: mark.to || NAMELESS })] : []), ...lines.map((l) => row({ ...l, to: l.isJoined ? l.to : shortName(l.to) }))] })
  })
}
