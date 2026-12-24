import assert from 'node:assert/strict'
import test from 'node:test'
import { keyOf, markOf, register, withMark } from './register.js'

function session({ verdict = { kind: 'passed' }, block } = {}) {
  const hooks = {}
  register((name, matcher, hook) => { hooks[name] = hook ?? matcher })
  const state = new Map()
  const $ = {
    state: { get: async (r) => ({ value: state.get(r.id) }), set: async (r, v) => { state.set(r.id, v) } },
    clock: { now: async () => 1766587200000 },
    process: { run: async () => { if (verdict instanceof Error) throw verdict; return { exitCode: 0, stdout: JSON.stringify(verdict) } } },
    ui: { log() {}, resolve: () => ({ Box: (p) => p.children.join('\n'), Text: (p) => p.children[0] }) },
  }
  const draw = (requestId, text) => hooks['ui.render']($, { requestId, props: { text } }, async () => text)
  return {
    draw,
    async step(answer, { toolUses = [], agentId, during } = {}) {
      const next = async function* () { await during?.(); yield { kind: 'text' }; return { answer, toolUses } }
      const stream = hooks['turn.step']($, { agentId }, next)
      while (!(await stream.next()).done);
    },
    stop: (text, during) => hooks['classic.Stop']($, { session_id: 's', last_assistant_message: text }, async () => { await during?.(); return block === undefined ? {} : { block } }),
    abort: () => hooks['turn.complete']($, { isAborted: true }, async () => ({})),
  }
}

test('пометка стоит до конца проверки и меняется на итог', async () => {
  const s = session()
  await s.step('Ответ\nтут')
  assert.match(await s.draw('a', 'Ответ тут'), /^=== ЧЕРНОВИК === НА ПРОВЕРКЕ .*\nОтвет тут\n=== ЧЕРНОВИК/)
  await s.stop('Ответ тут', async () => assert.match(await s.draw('a', 'Ответ тут'), /ЧЕРНОВИК/))
  assert.match(await s.draw('a', 'Ответ тут'), /^Ответ тут\n=== ПРОВЕРЕНО ===/)
})

test('два одинаковых ответа: у каждого своя пометка', async () => {
  const s = session()
  await s.step('Готово.')
  await s.draw('old', 'Готово.')
  await s.stop('Готово.')
  // Новый ответ рисуется по ходу потока: чужое «проверено» к нему не липнет
  await s.step('Готово.', { during: async () => assert.equal(await s.draw('new', 'Готово.'), 'Готово.') })
  assert.match(await s.draw('new', 'Готово.'), /ЧЕРНОВИК/)
  assert.match(await s.draw('old', 'Готово.'), /ПРОВЕРЕНО/)
})

test('сбой чтения исхода и незнакомый вид не дают «проверено»', async () => {
  for (const verdict of [new Error('timeout'), { kind: 'toString' }, {}, null]) {
    const s = session({ verdict })
    await s.step('Ответ')
    await s.stop('Ответ')
    assert.match(await s.draw('a', 'Ответ'), /ПРОВЕРКА НЕ ОТВЕТИЛА/)
  }
})

test('возврат называет утверждение, прерванный ход не висит на проверке', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'тест прошёл' }, block: 'причина' })
  await s.step('Ответ')
  await s.stop('Ответ')
  assert.match(await s.draw('a', 'Ответ'), /ИСПРАВЛЕНИЕ НИЖЕ .*«тест прошёл»/)
  await s.step('Второй')
  await s.abort()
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
  assert.deepEqual(markOf({ kind: 'passed' }, 'другой хук'), { kind: 'returned', note: '' })
  assert.equal(markOf({ kind: 'unchecked', note: 'я'.repeat(500) }).note.length, 120)
  let marks
  for (let step = 1; step <= 20; step++) marks = withMark(marks, { step, kind: 'passed' })
  assert.deepEqual([marks.length, marks[0].step], [8, 13])
  assert.equal(withMark(marks, { step: 20, kind: 'failed' }).length, 8)
})
