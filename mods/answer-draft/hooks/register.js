// Итоговый ответ хода: пока Stop-хуки его проверяют, вокруг текста стоит
// пометка «черновик», после проверки она меняется на итог. Судью мод не зовёт:
// он ждёт те же Stop-хуки из settings.json и читает исход из журнала chooks.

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
async function verdictOf($, sessionId, sinceMs) {
  try {
    const run = await $.process.run([CHOOKS, 'claim-verdict', '--session', sessionId, '--since-ms', String(sinceMs)], { timeoutMs: VERDICT_TIMEOUT_MS })
    if (run.exitCode === 0) return JSON.parse(run.stdout)
    $.ui.log('verdict not read: ' + run.stderr, { to: 'debug' })
  } catch (err) {
    $.ui.log('verdict not read: ' + err, { to: 'debug' })
  }
  return { kind: 'failed' }
}

// Остановку вернул другой хук, а утверждения прошли: ответ всё равно сменится
export function markOf(verdict, block) {
  const kind = block !== undefined ? 'returned' : verdict?.kind
  return { kind: Object.hasOwn(LOOK, kind) ? kind : 'failed', note: norm(verdict?.note).slice(0, 120) }
}

export function withMark(marks, mark) {
  return [...(marks ?? []).filter((m) => m.step !== mark.step), mark].slice(-MARKS_KEPT)
}

const isMainAnswer = (e, result) => e.agentId === undefined && result.toolUses.length === 0 && norm(result.answer) !== ''

// Объявлена на верхнем уровне: в другие функции Claude Code передать $ не даёт
async function put($, id, step, mark) {
  const at = clock(await $.clock.now())
  const { value } = await $.state.get({ plugin: 'answer-draft', key: 'mark', id })
  await $.state.set({ plugin: 'answer-draft', key: 'mark', id }, withMark(value, { step, at, note: '', ...mark }))
}

export function register(on) {
  // Номер запроса к модели в главном цикле. Одинаковые тексты различает он:
  // сообщение помнит, при каком запросе его нарисовали впервые, и берёт только
  // пометку своего запроса — новый «Готово.» не получит «проверено» от старого
  let step = 0
  const firstDrawn = new Map()
  // Ключ ответа, чья проверка ещё не кончилась
  let open

  // Пометка ставится, как только ответ модели закончен, до запуска Stop-хуков
  on('turn.step', async function* ($, e, next) {
    if (e.agentId === undefined) step++
    const result = yield* next(e)
    if (isMainAnswer(e, result)) {
      open = keyOf(result.answer)
      await put($, open, step, { kind: 'checking' })
    }
    return result
  })

  on('classic.Stop', async ($, e, next) => {
    if (e.agent_id !== undefined || !norm(e.last_assistant_message)) return next(e)
    const id = keyOf(e.last_assistant_message)
    const started = await $.clock.now()
    open = id
    await put($, id, step, { kind: 'checking' })
    const result = await next(e)
    await put($, id, step, markOf(await verdictOf($, e.session_id, started), result?.block))
    open = undefined
    return result
  })

  // Прерванный ход до Stop-хуков не доходит: пометка не остаётся «на проверке»
  on('turn.complete', async ($, e, next) => {
    if (e.agentId === undefined && e.isAborted && open !== undefined) {
      await put($, open, step, { kind: 'aborted' })
      open = undefined
    }
    return next(e)
  })

  on('ui.render', { component: 'AssistantMessage' }, async ($, e, next) => {
    if (!firstDrawn.has(e.requestId)) firstDrawn.set(e.requestId, step)
    const { value } = await $.state.get({ plugin: 'answer-draft', key: 'mark', id: keyOf(e.props.text) })
    const drawn = await next(e)
    const mark = value?.find((m) => m.step === firstDrawn.get(e.requestId))
    if (mark === undefined) return drawn
    const { Box, Text } = $.ui.resolve(e)
    const look = LOOK[mark.kind]
    const checking = mark.kind === 'checking'
    const line = '=== ' + look.label + ' === ' + mark.at + ' ===' + (mark.note ? ' «' + mark.note + '»' : '')
    const rule = () => Text({ color: look.color, bold: checking, children: [line] })
    return Box({ flexDirection: 'column', children: checking ? [rule(), drawn, rule()] : [drawn, rule()] })
  })
}
