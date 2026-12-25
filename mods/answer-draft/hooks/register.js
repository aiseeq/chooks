// Ответ с текстом, который пользователь отправит людям сам: вокруг него стоит
// рамка «черновик, на проверке», после проверки она меняется. На остальных
// ответах рамки нет. Черновик узнаёт chooks answer-marks, тот же признак, что у
// Stop-хука claim-stop.
//
// Рамку меняют двое. claim-stop сверяет только факты, поэтому делает её лишь
// красной; его исход мод читает из журнала chooks. Полную проверку ведёт свежий
// агент: её конец виден по строке «Проверил: <id>» в следующем ответе, и рамка
// прежнего черновика отсылает к нему. Зеленеет только новый ответ, где текст стоит
// под пометкой «ТЕКСТ ПРОВЕРЕН» вместе с этой строкой, и лишь после claim-stop.
//
// classic.Stop мод не оборачивает: пока обёртка ждёт хуки, Claude Code не пишет
// ответ в транскрипт, и claim-stop его там не находит. Конец проверки виден по
// turn.complete, а возврат ответа — по следующему запросу того же хода.

const CHOOKS = 'chooks'
const TIMEOUT_MS = 5000
// Сколько пометок держать у одного текста (одинаковые ответы) и сколько
// черновиков ждут свежего агента
const MARKS_KEPT = 8

const LOOK = {
  checking: { label: 'ЧЕРНОВИК === НА ПРОВЕРКЕ', color: 'yellow' },
  comparing: { label: 'ТЕКСТ ПРОВЕРЕН === СВЕРЯЮ ФАКТЫ', color: 'yellow' },
  passed: { label: 'ПРОВЕРЕНО', color: 'green' },
  unnumbered: { label: 'НЕТ НОМЕРА ПРОВЕРКИ, ТЕКСТ СЧИТАЙ ЧЕРНОВИКОМ', color: 'yellow' },
  concluded: { label: 'ПРОВЕРКА ЗАКОНЧЕНА, ИТОГ НИЖЕ', color: 'yellow' },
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

export function withMark(marks, mark) {
  return [...(marks ?? []).filter((m) => m.step !== mark.step), mark].slice(-MARKS_KEPT)
}

const isMainAnswer = (e, result) => e.agentId === undefined && result.toolUses.length === 0 && norm(result.answer) !== ''

// Функции с $ объявлены на верхнем уровне: в другие Claude Code передать его не даёт
//
// fresh — пометки, записанные раньше в том же событии: $.state.get внутри одного
// события своих записей не видит
async function put($, { id, step }, mark, fresh) {
  const at = clock(await $.clock.now())
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'mark', id })
  const marks = withMark(fresh.get(id) ?? value, { step, at, note: '', ...mark })
  await $.state.set({ plugin: 'answer-draft', key: 'mark', id }, marks)
  fresh.set(id, marks)
}

// Ответ, чья остановка не кончилась: { id, step, since, then }, then — пометка,
// если claim-stop не нашёл непроверенного факта. Лежит в состоянии,
// а не в переменной: перезагрузка мода его не теряет. Забывается только после
// записи пометки: сорванная запись сразу повторяется, а если сорвалась и вторая,
// её повторит следующее событие. Версия не даёт запоздавшему событию стереть уже
// следующий черновик. Возвращает step покрасневшего черновика
async function settle($, { isAborted }, fresh, retry = true) {
  try {
    const { value: open, version } = await $.state.get({ plugin: 'answer-draft', key: 'open' })
    if (!open) return undefined
    const sessionId = await $.session.id()
    const red = redOf(await ask($, ['claim-verdict', '--session', sessionId, '--since-ms', String(open.since)]))
    const mark = red ?? (isAborted ? { kind: 'aborted' } : open.then && { kind: open.then })
    if (mark) await put($, open, mark, fresh)
    await $.state.set({ plugin: 'answer-draft', key: 'open' }, null, { ifVersion: version })
    return red && open.step
  } catch (err) {
    $.ui.log('mark not settled: ' + err, { to: 'debug' })
    return retry ? settle($, { isAborted }, fresh, false) : undefined
  }
}

// Ответ готов, Stop-хуки ещё не запускались. Итог агента относится к прежним
// черновикам, новый черновик этого же ответа ждёт своего
async function mark($, answer, step, redStep, fresh) {
  const { draft, verified, checked } = await marksOf($, answer)
  if (!draft && !verified && !checked) return
  try {
    const { value } = await $.state.get({ plugin: 'answer-draft', key: 'waiting' })
    let waiting = value ?? []
    if (checked) {
      for (const prior of waiting) {
        const { value: marks } = await $.state.get({ plugin: 'answer-draft', key: 'mark', id: prior.id })
        const kind = marks?.find((m) => m.step === prior.step)?.kind
        // Красная пометка точнее отсылки к итогу
        if (prior.step !== redStep && (kind === 'checking' || kind === 'aborted')) await put($, prior, { kind: 'concluded' }, fresh)
      }
      waiting = []
    }
    if (draft || verified) {
      const own = { id: keyOf(answer), step }
      // Рамка у ответа одна: с новым черновиком рядом зелёной она не станет
      const then = draft ? undefined : checked ? 'passed' : 'unnumbered'
      await $.state.set({ plugin: 'answer-draft', key: 'open' }, { ...own, since: await $.clock.now(), then })
      await put($, own, { kind: draft ? 'checking' : 'comparing' }, fresh)
      if (draft) waiting = [...waiting, own].slice(-MARKS_KEPT)
    }
    await $.state.set({ plugin: 'answer-draft', key: 'waiting' }, waiting)
  } catch (err) {
    // Рамка не важнее ответа: сбой записи ход не срывает
    $.ui.log('answer not marked: ' + err, { to: 'debug' })
  }
}

export function register(on) {
  // Идущий запрос к модели в главном цикле. Одинаковые тексты различает он:
  // сообщение помнит, при каком запросе его нарисовали впервые, и берёт только
  // пометку своего запроса. После перезагрузки мода запрос неизвестен: пометка
  // берётся, только если она у текста одна, и дальше не меняется на чужую
  let step
  const firstDrawn = new Map()

  on('turn.step', async function* ($, e, next) {
    const fresh = new Map()
    let redStep
    if (e.agentId === undefined) {
      redStep = await settle($, {}, fresh)
      step = e.turnId + ':' + e.index
    }
    const result = yield* next(e) //nolint:frontend-money-arithmetic glint#money-arithmetic-yield-star-1224
    if (isMainAnswer(e, result)) await mark($, result.answer, e.turnId + ':' + e.index, redStep, fresh)
    return result
  })

  on('turn.complete', async ($, e, next) => {
    if (e.agentId === undefined) await settle($, { isAborted: e.isAborted }, new Map())
    return next(e)
  })

  on('ui.render', { component: 'AssistantMessage' }, async ($, e, next) => {
    const { value } = await $.state.get({ plugin: 'answer-draft', key: 'mark', id: keyOf(e.props.text) })
    if (!firstDrawn.has(e.requestId)) firstDrawn.set(e.requestId, step ?? (value?.length === 1 ? value[0].step : null))
    const drawn = await next(e)
    const own = firstDrawn.get(e.requestId)
    const mark = value?.find((m) => m.step === own)
    if (mark === undefined) return drawn
    const { Box, Text } = $.ui.resolve(e)
    const look = LOOK[mark.kind]
    const checking = mark.kind === 'checking' || mark.kind === 'comparing'
    const line = '=== ' + look.label + ' === ' + mark.at + ' ===' + (mark.note ? ' «' + mark.note + '»' : '')
    const rule = () => Text({ color: look.color, bold: checking, children: [line] })
    return Box({ flexDirection: 'column', children: checking ? [rule(), drawn, rule()] : [drawn, rule()] })
  })
}
