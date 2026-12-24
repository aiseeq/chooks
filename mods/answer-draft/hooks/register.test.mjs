import assert from 'node:assert/strict'
import test from 'node:test'
import { keyOf, markOf, register, withMark } from './register.js'

function session({ verdict = { kind: 'passed' } } = {}) {
  const hooks = {}
  const state = new Map()
  // Как в Claude Code: get внутри одного события читает состояние на его начало
  let moment = new Map()
  const load = () => register((name, matcher, hook) => {
    hooks[name] = (...args) => { moment = new Map(state); return (hook ?? matcher)(...args) }
  })
  load()
  let index = 0
  const $ = {
    state: { get: async (r) => ({ value: moment.get(r.id ?? r.key) }), set: async (r, v) => { state.set(r.id ?? r.key, v) } },
    session: { id: async () => 's' },
    clock: { now: async () => 1766587200000 },
    process: { run: async () => { if (verdict instanceof Error) throw verdict; return { exitCode: 0, stdout: JSON.stringify(verdict) } } },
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
  for (const verdict of [new Error('timeout'), { kind: 'toString' }, {}, null]) {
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
  assert.match(await s.draw('a', 'Готово.'), /ИСПРАВЛЕНИЕ НИЖЕ/)
  assert.match(await s.draw('b', 'Готово.'), /ЧЕРНОВИК/)
  await s.complete()
  assert.match(await s.draw('b', 'Готово.'), /ПРОВЕРЕНО/)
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
  assert.match(await s.draw('a', 'Ответ'), /ИСПРАВЛЕНИЕ НИЖЕ .*«тест прошёл»/)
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
