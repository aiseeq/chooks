import assert from 'node:assert/strict'
import test from 'node:test'
import { keyOf, markOf, register, withMark } from './register.js'

function session({ verdict = { kind: 'passed' } } = {}) {
  const hooks = {}
  let slow
  const calls = []
  const state = new Map()
  // Как в Claude Code: get внутри одного события читает состояние на его начало
  let moment = new Map()
  const load = () => register((name, matcher, hook) => {
    hooks[name] = (...args) => { moment = new Map(state); return (hook ?? matcher)(...args) }
  })
  load()
  let index = 0
  let now = 1766587200000
  const failSet = { left: 0 }
  const $ = {
    state: {
      get: async (r) => ({ value: moment.get(r.id ?? r.key), version: moment.get('version ' + (r.id ?? r.key)) ?? 0 }),
      set: async (r, v, { ifVersion } = {}) => {
        if (failSet.left-- > 0) throw new Error('set')
        const key = r.id ?? r.key
        const version = state.get('version ' + key) ?? 0
        if (ifVersion !== undefined && ifVersion !== version) return { isSet: false, version }
        state.set(key, v).set('version ' + key, version + 1)
        return { isSet: true, version: version + 1 }
      },
    },
    session: { id: async () => 's' },
    clock: { now: async () => now },
    process: { run: async (argv) => {
      calls.push(argv)
      const wait = slow
      slow = undefined
      await wait
      if (verdict instanceof Error) throw verdict
      if (verdict.exitCode) return { stderr: 'нет', stdout: '{"kind":"passed"}', ...verdict }
      return { exitCode: 0, stdout: JSON.stringify(verdict) }
    } },
    ui: { log() {}, resolve: () => ({ Box: (p) => p.children.join('\n'), Text: (p) => p.children[0] }) },
  }
  const draw = (requestId, text) => hooks['ui.render']($, { requestId, props: { text } }, async () => text)
  return {
    draw,
    async step(answer, { toolUses = [], agentId, during, turnId = answer } = {}) {
      const next = async function* () { await during?.(); yield { kind: 'text' }; return { answer, toolUses } }
      const stream = hooks['turn.step']($, { agentId, turnId, index: index++ }, next)
      while (!(await stream.next()).done);
    },
    complete: (e = {}) => hooks['turn.complete']($, { isAborted: false, ...e }, async () => ({})),
    hooks,
    load,
    calls,
    failSet,
    state,
    tick: (ms) => { now += ms },
    slowOnce: (promise) => { slow = promise },
    verdict: (v) => { verdict = v },
  }
}

test('пометка стоит до конца проверки и меняется на итог', async () => {
  const s = session()
  await s.step('Ответ\nтут')
  assert.match(await s.draw('a', 'Ответ тут'), /^=== ЧЕРНОВИК === НА ПРОВЕРКЕ .*\nОтвет тут\n=== ЧЕРНОВИК/)
  await s.complete({ agentId: 'x' })
  assert.match(await s.draw('a', 'Ответ тут'), /ЧЕРНОВИК/)
  await s.complete()
  assert.match(await s.draw('a', 'Ответ тут'), /^Ответ тут\n=== ПРОВЕРЕНО ===/)
})

test('два одинаковых ответа: у каждого своя пометка', async () => {
  const s = session()
  await s.step('Готово.')
  await s.draw('old', 'Готово.')
  await s.complete()
  // Новый ответ рисуется по ходу потока: чужое «проверено» к нему не липнет
  await s.step('Готово.', { during: async () => assert.equal(await s.draw('new', 'Готово.'), 'Готово.') })
  assert.match(await s.draw('new', 'Готово.'), /ЧЕРНОВИК/)
  assert.match(await s.draw('old', 'Готово.'), /ПРОВЕРЕНО/)
})

test('сбой чтения исхода и незнакомый вид не дают «проверено»', async () => {
  for (const verdict of [new Error('timeout'), { exitCode: 1 }, { kind: 'toString' }, {}]) {
    const s = session({ verdict })
    await s.step('Ответ')
    await s.complete()
    assert.match(await s.draw('a', 'Ответ'), /ПРОВЕРКА НЕ ОТВЕТИЛА/)
  }
})

test('возвращённый ответ повторён дословно: прежняя пометка не остаётся на проверке', async () => {
  const s = session()
  await s.step('Готово.', { turnId: 't' })
  await s.draw('a', 'Готово.')
  await s.step('Готово.', { turnId: 't' })
  assert.match(await s.draw('a', 'Готово.'), /ВОЗВРАЩЁН, ИТОГ НИЖЕ/)
  assert.match(await s.draw('b', 'Готово.'), /ЧЕРНОВИК/)
  await s.complete()
  assert.match(await s.draw('b', 'Готово.'), /ПРОВЕРЕНО/)
})

test('исход спрашивается у своей сессии с конца ответа, один раз', async () => {
  const s = session()
  s.tick(5000)
  await s.step('Ответ')
  s.tick(9000)
  await s.complete()
  await s.complete()
  assert.deepEqual(s.calls, [['chooks', 'claim-verdict', '--session', 's', '--since-ms', '1766587205000']])
  assert.equal(s.state.get('open'), null)
})

test('после перезагрузки старый ответ не берёт пометку нового', async () => {
  for (const [text, want] of [['Готово.', /С ОГОВОРКОЙ/], ['Другое', /С ОГОВОРКОЙ/]]) {
    const s = session({ verdict: { kind: 'marked' } })
    await s.step('Готово.', { turnId: 'one' })
    await s.draw('old', 'Готово.')
    await s.complete()
    s.load()
    await s.draw('old', 'Готово.')
    s.verdict({ kind: 'passed' })
    await s.step(text, { turnId: 'two' })
    await s.draw('new', text)
    await s.complete()
    assert.match(await s.draw('old', 'Готово.'), want)
    assert.match(await s.draw('new', text), /ПРОВЕРЕНО ===/)
  }
  // Возобновлённая сессия: у старого ответа пометки нет и не появится
  const s = session()
  await s.draw('old', 'Готово.')
  await s.step('Готово.')
  await s.draw('new', 'Готово.')
  await s.complete()
  assert.equal(await s.draw('old', 'Готово.'), 'Готово.')
})

test('один сбой записи итога: рамка сменяется в том же конце хода', async () => {
  for (const isAborted of [false, true]) {
    const s = session()
    await s.step('Ответ')
    await s.draw('a', 'Ответ')
    s.failSet.left = 1
    await s.complete({ isAborted })
    assert.match(await s.draw('a', 'Ответ'), isAborted ? /ХОД ПРЕРВАН/ : /ПРОВЕРЕНО ===/)
  }
})

test('два сбоя записи итога подряд: пометку сменит следующее событие', async () => {
  for (const isAborted of [false, true]) {
    const s = session()
    await s.step('Ответ', { turnId: 't' })
    await s.draw('a', 'Ответ')
    s.failSet.left = 2
    await s.complete({ isAborted })
    assert.match(await s.draw('a', 'Ответ'), /ЧЕРНОВИК/)
    s.failSet.left = 0
    await s.step('Смотрю.', { turnId: 'u', toolUses: [{}] })
    assert.match(await s.draw('a', 'Ответ'), /=== ПРОВЕРЕНО/)
  }
})

test('запоздавший итог прежнего ответа не оставляет следующий на проверке', async () => {
  const s = session()
  await s.step('Первый', { turnId: 't' })
  await s.draw('a', 'Первый')
  let wake
  s.slowOnce(new Promise((resolve) => { wake = resolve }))
  const late = s.step('', { turnId: 't' })
  await s.complete({ isAborted: true })
  await s.step('Второй', { turnId: 'u' })
  await s.draw('b', 'Второй')
  wake()
  await late
  await s.complete()
  assert.match(await s.draw('b', 'Второй'), /ПРОВЕРЕНО ===/)
})

test('сбой записи в начале шага, который сам даёт ответ', async () => {
  const s = session()
  await s.step('Первый', { turnId: 't' })
  await s.draw('a', 'Первый')
  s.failSet.left = 2
  await s.step('Второй', { turnId: 't' })
  assert.match(await s.draw('a', 'Первый'), /ВОЗВРАЩЁН/)
  assert.match(await s.draw('b', 'Второй'), /ЧЕРНОВИК/)
})

test('два одинаковых ответа с разным исходом: перезагрузка не приписывает чужой', async () => {
  const s = session({ verdict: { kind: 'unchecked' } })
  await s.step('Готово.', { turnId: 'one' })
  await s.draw('a', 'Готово.')
  await s.complete()
  s.verdict({ kind: 'passed' })
  await s.step('Готово.', { turnId: 'two' })
  await s.draw('b', 'Готово.')
  await s.complete()
  s.load()
  assert.equal(await s.draw('a', 'Готово.'), 'Готово.')
})

test('classic.Stop не оборачивается: иначе ответа нет в транскрипте до конца хуков', () => {
  assert.deepEqual(Object.keys(session().hooks).sort(), ['turn.complete', 'turn.step', 'ui.render'])
})

test('мод перезагружен посреди проверки: пометка всё равно сменяется', async () => {
  for (const isAborted of [false, true]) {
    const s = session()
    await s.step('Ответ')
    await s.draw('a', 'Ответ')
    s.load()
    assert.match(await s.draw('a', 'Ответ'), /ЧЕРНОВИК/)
    await s.complete({ isAborted })
    assert.match(await s.draw('a', 'Ответ'), isAborted ? /ХОД ПРЕРВАН/ : /^Ответ\n=== ПРОВЕРЕНО/)
  }
})

test('возврат называет утверждение, прерванный ход не висит на проверке', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'тест прошёл' } })
  await s.step('Ответ', { turnId: 't' })
  await s.draw('a', 'Ответ')
  await s.step('Смотрю.', { turnId: 't', toolUses: [{}] })
  assert.match(await s.draw('a', 'Ответ'), /ВОЗВРАЩЁН, ИТОГ НИЖЕ .*«тест прошёл»/)
  await s.step('Второй')
  await s.complete({ isAborted: true })
  assert.match(await s.draw('b', 'Второй'), /ХОД ПРЕРВАН/)
})

test('фраза перед инструментом и суб-агент без пометки', async () => {
  const s = session()
  await s.step('Смотрю.', { toolUses: [{}] })
  assert.equal(await s.draw('a', 'Смотрю.'), 'Смотрю.')
  await s.step('Отчёт', { agentId: 'x' })
  assert.equal(await s.draw('b', 'Отчёт'), 'Отчёт')
})

test('keyOf, markOf, withMark', () => {
  assert.equal(keyOf(' а\n б '), keyOf('а б'))
  assert.equal(new Set(['Готово.', 'Готово', 'аб', 'ба', ''].map(keyOf)).size, 5)
  assert.match(keyOf(''), /^[0-9a-f]{16}$/)
  assert.deepEqual(markOf({ kind: 'passed' }, true), { kind: 'returned', note: '' })
  assert.equal(markOf({ kind: 'failed' }, true).kind, 'failed')
  assert.equal(markOf({ kind: 'unchecked', note: 'я'.repeat(500) }).note.length, 120)
  let marks
  for (let step = 1; step <= 20; step++) marks = withMark(marks, { step, kind: 'passed' })
  assert.deepEqual([marks.length, marks[0].step], [8, 13])
  assert.equal(withMark(marks, { step: 20, kind: 'failed' }).length, 8)
})
