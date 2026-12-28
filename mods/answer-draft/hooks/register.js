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
  if (!['НА ПРОВЕРКЕ', 'ТЕКСТ ПРОВЕРЕН', 'Проверил:'].some((s) => answer.includes(s))) return {}
  return (await ask($, ['answer-marks', '--', answer])) ?? {}
}

// Красная пометка по исходу claim-stop; undefined — рамка ждёт свежего агента
export function redOf(verdict) {
  if (verdict?.kind !== 'returned' && verdict?.kind !== 'unchecked') return undefined
  return { kind: verdict.kind, note: norm(verdict.note).slice(0, 120) }
}

const nameOf = (to) => norm((to ?? '').toLowerCase().replaceAll('ё', 'е').replace(/[^\p{L}\p{N}]+/gu, ' '))

// Адресат без уточнения: «Маша** (версия 2)» — «Маша»
const baseOf = (to) => nameOf((to ?? '').split(/\*\*|\(/)[0])

// Уточнение бывает только у одной из пометок; два разных — разные тексты
function isSame(a, b) {
  if (nameOf(a) === nameOf(b)) return nameOf(a) !== ''
  return baseOf(a) !== '' && baseOf(a) === baseOf(b) && [a, b].some((to) => nameOf(to) === baseOf(to))
}

// Раздаёт итоги агента черновикам: result у черновика — вид пометки. Итог
// относится к своему адресату; адресата нет у итога или у черновика — только
// когда ждёт один черновик и пришёл один такой итог. waiting меняется на месте
export function resolve(waiting, results) {
  const pending = () => waiting.flatMap((w) => w.drafts).filter((d) => d.result === undefined)
  const rest = results.filter((r) => {
    // Подошёл нескольким по имени без уточнения — чей он, не узнать
    const alike = pending().filter((d) => isSame(d.to, r.to))
    const own = alike.findLast((d) => nameOf(d.to) === nameOf(r.to)) ?? (alike.length === 1 ? alike[0] : undefined)
    if (own) own.result = r.kind
    return !own
  })
  const [only, ...others] = pending()
  if (only && others.length === 0 && rest.length === 1 && !(nameOf(only.to) && nameOf(rest[0].to))) only.result = rest[0].kind
}

// Рамка ответа по итогам его черновиков; undefined — прежняя. Рамка у ответа одна:
// зелёная — когда без правок прошли все. Возврат claim-stop агент видел, и итог
// после него — ответ на возврат. О факте, который остался непроверенным и после
// возврата (unchecked), агенту не сообщают: такую красную итог не меняет
export function frameOf(drafts, { kind, facts }) {
  const has = (...results) => drafts.some((d) => results.includes(d.result))
  if (kind === 'returned') return drafts.length > 0 && drafts.every((d) => d.result === 'clean') ? 'passed' : undefined
  if (LOOK[kind]?.color === 'red') return undefined
  if (has('fixed', 'dropped')) return 'replaced'
  if (has('stale')) return 'stale'
  if (drafts.length === 0 || has(undefined) || kind === 'aborted') return undefined
  return facts ? 'passed' : 'unread'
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
  const { marks: before } = await read($, { id, step }, fresh)
  const marks = withMark(before, { step, at, note: '', ...mark })
  await twice(() => $.state.set({ plugin: 'answer-draft', key: 'frame', id }, marks))
  fresh.set(id, marks)
}

// Ожидающие итога; fresh — как у read
async function readWaiting($, fresh) {
  if (fresh.has('waiting')) return fresh.get('waiting')
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'waiting' })
  return value ?? []
}

async function putWaiting($, list, fresh) {
  const waiting = list.slice(-WAITING_KEPT)
  await twice(() => $.state.set({ plugin: 'answer-draft', key: 'waiting' }, waiting))
  fresh.set('waiting', waiting)
}

// Ответ, чья остановка не кончилась: { id, step, since, then, ready }, ready —
// тексты «ТЕКСТ ПРОВЕРЕН» в нём, then —
// пометка, если claim-stop не нашёл непроверенного факта. Лежит в состоянии, а не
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
    const mark = redOf(verdict) ?? calmOf(open, { isCompared, isOver: isEnd || !isOwn || verdict?.late, isAborted })
    // Черновик ждёт свежего агента, а прошла ли сверка фактов, понадобится его итогу
    if (mark) await put($, open, mark, fresh)
    else await put($, open, { ...(await read($, open, fresh)).own, facts: isCompared }, fresh)
    // Проверенный текст вернули: он, как черновик, ждёт, что факт подтвердят
    if (mark?.kind === 'returned' && open.ready?.length) {
      const waiting = await readWaiting($, fresh)
      await putWaiting($, [...waiting.filter((w) => w.step !== open.step), { id: open.id, step: open.step, drafts: open.ready }], fresh)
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

// Ответ готов, Stop-хуки ещё не запускались. Итоги агента относятся к прежним
// черновикам, новый черновик этого же ответа ждёт своего
async function mark($, answer, step, fresh) {
  // Прежний chooks marks не отдаёт: черновик ждёт без адресата, итоги не видны
  const { draft, verified, checked, marks = draft ? [{ kind: 'draft', to: '' }] : [] } = await marksOf($, answer)
  const results = marks.filter((m) => m.kind !== 'draft' && m.checked)
  if (!draft && !verified && results.length === 0) return
  try {
    const prior = structuredClone(await readWaiting($, fresh))
    // Записи прежнего мода составом черновиков не богаты
    for (const w of prior) w.drafts ??= [{ to: '' }]
    resolve(prior, results)
    const drafts = marks.filter((m) => m.kind === 'draft').map(({ to }) => ({ to }))
    // Новый текст тому же адресату: прежнему итога уже не будет
    for (const d of prior.flatMap((w) => w.drafts)) if (d.result === undefined && drafts.some((n) => isSame(n.to, d.to))) d.result = 'stale'
    let waiting = []
    for (const w of prior) {
      let isWritten = true
      try {
        const { own } = await read($, w, fresh)
        const kind = own && frameOf(w.drafts, own)
        if (kind && kind !== own.kind) await put($, w, { kind, facts: own.facts }, fresh)
      } catch (err) {
        $.ui.log('draft result not shown: ' + err, { to: 'debug' })
        isWritten = false
      }
      if (!isWritten || w.drafts.some((d) => d.result === undefined)) waiting.push(w)
    }
    if (draft || verified) {
      const own = { id: keyOf(answer), step }
      // Рамка у ответа одна: с новым черновиком рядом зелёной она не станет
      const isNumbered = checked && marks.every((m) => m.kind !== 'fixed' || m.checked)
      const then = draft ? undefined : isNumbered ? 'passed' : 'unnumbered'
      const ready = draft ? [] : marks.filter((m) => m.kind === 'fixed').map(({ to }) => ({ to }))
      const since = await $.clock.now()
      await twice(() => $.state.set({ plugin: 'answer-draft', key: 'open' }, { ...own, since, then, ready }))
      await put($, own, { kind: draft ? 'checking' : 'comparing' }, fresh)
      if (draft) waiting = [...waiting, { ...own, drafts }]
    }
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
    if (isMainAnswer(e, result)) await mark($, result.answer, e.turnId + ':' + e.index, fresh)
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
    if (look === undefined) return drawn
    const { Box, Text } = $.ui.resolve(e)
    const checking = mark.kind === 'checking' || mark.kind === 'comparing'
    const line = '=== ' + look.label + ' === ' + mark.at + ' ===' + (mark.note ? ' «' + mark.note + '»' : '')
    // Только под текстом: он уже нарисован, и строка над ним сдвинула бы его. Верх
    // длинного текста за экраном не перерисовывается, строка на границе вышла бы дважды
    // или пропала. По той же причине высота рамки постоянна: одна строка
    return Box({ flexDirection: 'column', children: [drawn, Text({ color: look.color, bold: checking, wrap: 'truncate-end', children: [line] })] })
  })
}
