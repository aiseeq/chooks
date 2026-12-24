// Итоговый ответ хода: пока Stop-хуки его проверяют, вокруг текста стоит
// пометка «черновик», после проверки она меняется на итог. Судью мод не зовёт:
// исход Stop-хука claim-stop он читает из журнала chooks.
//
// classic.Stop мод не оборачивает: пока обёртка ждёт хуки, Claude Code не пишет
// ответ в транскрипт, и claim-stop его там не находит. Конец проверки виден по
// turn.complete, а возврат ответа — по следующему запросу того же хода.

const CHOOKS = 'chooks'
const VERDICT_TIMEOUT_MS = 5000
// Сколько пометок держать у одного текста: одинаковые короткие ответы
const MARKS_KEPT = 8

const LOOK = {
  checking: { label: 'ЧЕРНОВИК === НА ПРОВЕРКЕ', color: 'yellow' },
  passed: { label: 'ПРОВЕРЕНО', color: 'green' },
  nofact: { label: 'ФАКТОВ ДЛЯ ПРОВЕРКИ НЕТ', color: 'green' },
  returned: { label: 'НЕ ПРОВЕРЕНО, ИСПРАВЛЕНИЕ НИЖЕ', color: 'red' },
  unchecked: { label: 'НЕ ПРОВЕРЕНО', color: 'red' },
  failed: { label: 'ПРОВЕРКА НЕ ОТВЕТИЛА', color: 'yellow' },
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

// Исход этой остановки из журнала claim-check. Не прочитан — «не ответила»:
// непроверенный ответ не выдаётся за проверенный
async function verdictOf($, sinceMs) {
  try {
    const sessionId = await $.session.id()
    const run = await $.process.run([CHOOKS, 'claim-verdict', '--session', sessionId, '--since-ms', String(sinceMs)], { timeoutMs: VERDICT_TIMEOUT_MS })
    if (run.exitCode === 0) return JSON.parse(run.stdout)
    $.ui.log('verdict not read: ' + run.stderr, { to: 'debug' })
  } catch (err) {
    $.ui.log('verdict not read: ' + err, { to: 'debug' })
  }
  return { kind: 'failed' }
}

// goesOn — ход продолжился: ответ вернул другой хук, хотя утверждения прошли, и
// он всё равно сменится. Без исхода проверки возврат не утверждается
export function markOf(verdict, goesOn) {
  const known = Object.hasOwn(LOOK, verdict?.kind) ? verdict.kind : 'failed'
  return { kind: goesOn && known !== 'failed' ? 'returned' : known, note: norm(verdict?.note).slice(0, 120) }
}

export function withMark(marks, mark) {
  return [...(marks ?? []).filter((m) => m.step !== mark.step), mark].slice(-MARKS_KEPT)
}

const isMainAnswer = (e, result) => e.agentId === undefined && result.toolUses.length === 0 && norm(result.answer) !== ''

// Функции с $ объявлены на верхнем уровне: в другие Claude Code передать его не даёт
//
// written — пометки этого текста, записанные раньше в том же событии: $.state.get
// внутри одного события своих записей не видит
async function put($, id, step, mark, written) {
  const at = clock(await $.clock.now())
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'mark', id })
  const marks = withMark(written ?? value, { step, at, note: '', ...mark })
  await $.state.set({ plugin: 'answer-draft', key: 'mark', id }, marks)
  return marks
}

// Ответ, чья проверка не кончилась: { id, step, turnId, since }. Лежит в
// состоянии, а не в переменной: перезагрузка мода посреди проверки не оставит
// пометку «на проверке» навсегда
async function takeOpen($) {
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'open' })
  if (value) await $.state.set({ plugin: 'answer-draft', key: 'open' }, null)
  return value ?? undefined
}

async function settle($, open, goesOn) {
  return put($, open.id, open.step, markOf(await verdictOf($, open.since), goesOn))
}

export function register(on) {
  // Идущий запрос к модели в главном цикле. Одинаковые тексты различает он:
  // сообщение помнит, при каком запросе его нарисовали впервые, и берёт только
  // пометку своего запроса — новый «Готово.» не получит «проверено» от старого.
  // После перезагрузки мода запрос неизвестен: берётся последняя пометка текста
  let step
  const firstDrawn = new Map()

  // Пометка ставится, как только ответ модели закончен, до запуска Stop-хуков
  on('turn.step', async function* ($, e, next) {
    let checked
    let settled
    if (e.agentId === undefined) {
      checked = await takeOpen($)
      if (checked !== undefined) settled = await settle($, checked, checked.turnId === e.turnId)
      step = e.turnId + ':' + e.index
    }
    const result = yield* next(e)
    if (isMainAnswer(e, result)) {
      const id = keyOf(result.answer)
      const own = e.turnId + ':' + e.index
      await $.state.set({ plugin: 'answer-draft', key: 'open' }, { id, step: own, turnId: e.turnId, since: await $.clock.now() })
      await put($, id, own, { kind: 'checking' }, checked?.id === id ? settled : undefined)
    }
    return result
  })

  // Прерванный ход итога проверки не ждёт: пометка не остаётся «на проверке»
  on('turn.complete', async ($, e, next) => {
    const checked = e.agentId === undefined ? await takeOpen($) : undefined
    if (checked !== undefined) {
      if (e.isAborted) await put($, checked.id, checked.step, { kind: 'aborted' })
      else await settle($, checked, false)
    }
    return next(e)
  })

  on('ui.render', { component: 'AssistantMessage' }, async ($, e, next) => {
    if (step !== undefined && !firstDrawn.has(e.requestId)) firstDrawn.set(e.requestId, step)
    const { value } = await $.state.get({ plugin: 'answer-draft', key: 'mark', id: keyOf(e.props.text) })
    const drawn = await next(e)
    const own = firstDrawn.get(e.requestId)
    const mark = own === undefined ? value?.at(-1) : value?.find((m) => m.step === own)
    if (mark === undefined) return drawn
    const { Box, Text } = $.ui.resolve(e)
    const look = LOOK[mark.kind]
    const checking = mark.kind === 'checking'
    const line = '=== ' + look.label + ' === ' + mark.at + ' ===' + (mark.note ? ' «' + mark.note + '»' : '')
    const rule = () => Text({ color: look.color, bold: checking, children: [line] })
    return Box({ flexDirection: 'column', children: checking ? [rule(), drawn, rule()] : [drawn, rule()] })
  })
}
