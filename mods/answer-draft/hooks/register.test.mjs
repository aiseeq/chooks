import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { keyOf, redOf, register, withMark } from './register.js'

const DRAFT = 'ЧЕРНОВИК, НА ПРОВЕРКЕ: '
const READY = 'ТЕКСТ ПРОВЕРЕН: '
const CHECKED = ' Проверил: a07277f2'

function session({ verdict = { kind: 'passed' }, marksFail = false } = {}) {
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
  const colors = []
  let turn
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
      if (argv[1] === 'answer-marks') {
        if (marksFail) throw new Error('marks')
        const has = (mark) => argv[3].includes(mark)
        return { exitCode: 0, stdout: JSON.stringify({ draft: has(DRAFT), verified: has(READY), checked: has(CHECKED) }) }
      }
      const wait = slow
      slow = undefined
      await wait
      if (verdict instanceof Error) throw verdict
      if (verdict.exitCode) return { stderr: 'нет', stdout: '{"kind":"passed"}', ...verdict }
      return { exitCode: 0, stdout: JSON.stringify(verdict) }
    } },
    ui: { log() {}, resolve: () => ({ Box: (p) => p.children.join('\n'), Text: (p) => { colors.push(p.color); return p.children[0] } }) },
  }
  const draw = (requestId, text) => { colors.length = 0; return drawing(requestId, text) }
  const drawing = (requestId, text) => hooks['ui.render']($, { requestId, props: { text } }, async () => text)
  return {
    draw,
    color: () => [...new Set(colors)].join(),
    async step(answer, { toolUses = [], agentId, during, turnId = answer } = {}) {
      if (agentId === undefined) turn = turnId
      const next = async function* () { await during?.(); yield { kind: 'text' }; return { answer, toolUses } }
      const stream = hooks['turn.step']($, { agentId, turnId, index: index++ }, next)
      while (!(await stream.next()).done);
    },
    complete: (e = {}) => hooks['turn.complete']($, { isAborted: false, turnId: turn, ...e }, async () => ({})),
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

const GREEN = /=== ПРОВЕРЕНО ===/
const FULL = READY + 'текст' + CHECKED

test('зелёная — только в конце своего хода', async () => {
  // Продолжение того же хода: ответ вернул какой-то Stop-хук
  const s = session({ verdict: { kind: 'failed' } })
  await s.step(FULL, { turnId: 't' })
  await s.draw('a', FULL)
  await s.step('Перепроверяю.', { turnId: 't', toolUses: [{}] })
  await s.complete()
  assert.match(await s.draw('a', FULL), /ОТВЕТ ВОЗВРАЩЁН НА ДОРАБОТКУ/)
  assert.equal(s.color(), 'yellow')
  // Конец чужого хода и конец суб-агента сверку не заканчивают
  for (const foreign of [{ turnId: 'old' }, { agentId: 'x' }]) {
    const n = session({ verdict: { kind: 'returned', note: 'факт' } })
    await n.step(FULL, { turnId: 't' })
    await n.draw('a', FULL)
    n.verdict({ kind: 'passed' })
    await n.complete(foreign)
    assert.match(await n.draw('a', FULL), /СВЕРЯЮ ФАКТЫ/)
    n.verdict({ kind: 'returned', note: 'факт' })
    await n.complete()
    assert.match(await n.draw('a', FULL), /НЕ ОТПРАВЛЯЙ/)
  }
  // Новый ход начался раньше, чем обработан конец прежнего
  for (const isAborted of [false, true]) {
    for (const [kind, frame] of [['passed', GREEN], ['failed', /НЕ ПОЛУЧЕН/]]) {
      const s2 = session({ verdict: { kind } })
      await s2.step(FULL, { turnId: 't' })
      await s2.draw('a', FULL)
      await s2.step('Дальше.', { turnId: 'u' })
      await s2.complete({ turnId: 't', isAborted })
      assert.match(await s2.draw('a', FULL), frame, kind + isAborted)
    }
  }
})

test('прерванный ход с непрочитанным исходом позже не зеленеет', async () => {
  const s = session({ verdict: new Error('timeout') })
  await s.step(FULL, { turnId: 't' })
  await s.draw('a', FULL)
  await s.complete({ isAborted: true })
  s.verdict({ kind: 'passed' })
  await s.step('Дальше.', { turnId: 'u' })
  assert.match(await s.draw('a', FULL), /ХОД ПРЕРВАН/)
})

test('непрочитанный исход зелёной рамки не даёт, его читает следующий запрос', async () => {
  for (const broken of [new Error('timeout'), { exitCode: 1 }]) {
    for (const [later, want, color] of [[{ kind: 'returned', note: 'факт' }, /НЕ ОТПРАВЛЯЙ.*«факт»/, 'red'], [{ kind: 'passed' }, GREEN, 'green']]) {
      const s = session({ verdict: broken })
      await s.step(FULL, { turnId: 't' })
      await s.draw('a', FULL)
      await s.complete()
      assert.match(await s.draw('a', FULL), /ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН/)
      assert.equal(s.color(), 'yellow')
      s.verdict(later)
      await s.step('Дальше.', { turnId: 'u' })
      assert.match(await s.draw('a', FULL), want)
      assert.equal(s.color(), color)
    }
  }
})

test('цвет: зелёная одна, красные — непроверенный факт', async () => {
  const cases = [
    [FULL, { kind: 'passed' }, 'yellow', 'green'],
    [FULL, { kind: 'nofact' }, 'yellow', 'green'],
    [FULL, { kind: 'marked' }, 'yellow', 'green'],
    [FULL, { kind: 'failed' }, 'yellow', 'yellow'],
    [FULL, {}, 'yellow', 'yellow'],
    [FULL, { kind: 'returned' }, 'yellow', 'red'],
    [FULL, { kind: 'unchecked' }, 'yellow', 'red'],
    [READY + 'текст', { kind: 'passed' }, 'yellow', 'yellow'],
    [DRAFT + 'текст', { kind: 'passed' }, 'yellow', 'yellow'],
  ]
  for (const [text, verdict, before, after] of cases) {
    const s = session({ verdict })
    await s.step(text)
    await s.draw('a', text)
    assert.equal(s.color(), before)
    await s.complete()
    await s.draw('a', text)
    assert.equal(s.color(), after, text + verdict.kind)
  }
})

test('сбой записи отсылки к итогу: повтор, затем следующий итог', async () => {
  for (const left of [1, 2]) {
    const s = session()
    await s.step(DRAFT)
    await s.draw('a', DRAFT)
    await s.complete()
    s.failSet.left = left
    await s.step('Готово.' + CHECKED)
    s.failSet.left = 0
    if (left === 2) {
      assert.match(await s.draw('a', DRAFT), FRAME)
      await s.step('Ещё раз.' + CHECKED)
    }
    assert.match(await s.draw('a', DRAFT), /ИТОГ НИЖЕ/)
  }
})

test('девятый черновик не вытесняет первый, пометка неизвестного вида не рисуется', async () => {
  const s = session()
  for (let i = 0; i < 9; i++) {
    await s.step(DRAFT + i)
    await s.draw('m' + i, DRAFT + i)
    await s.complete()
  }
  await s.step('Готово.' + CHECKED)
  assert.match(await s.draw('m0', DRAFT + 0), /ИТОГ НИЖЕ/)
  s.state.set(keyOf(DRAFT + 0), [{ step: DRAFT + 0 + ':0', kind: 'nofact', at: '', note: '' }])
  assert.equal(await s.draw('m0', DRAFT + 0), DRAFT + 0)
})

const FRAME = /^=== ЧЕРНОВИК === НА ПРОВЕРКЕ .*\n[^]*\n=== ЧЕРНОВИК/

test('обычный ответ, фраза перед инструментом и суб-агент: рамки нет, процесс не запускается', async () => {
  const s = session()
  await s.step('Тест прошёл.')
  await s.step(DRAFT + 'x', { toolUses: [{}] })
  await s.step(DRAFT + 'y', { agentId: 'x' })
  await s.complete()
  for (const text of ['Тест прошёл.', DRAFT + 'x', DRAFT + 'y']) assert.equal(await s.draw(text, text), text)
  assert.deepEqual(s.calls, [])
})

test('рассказ о пометке: chooks черновика не нашёл, рамки нет', async () => {
  const s = session()
  const text = 'Ставим пометку «ЧЕРНОВИК, НА ПРОВЕРКЕ».'
  await s.step(text)
  await s.complete()
  assert.equal(await s.draw('a', text), text)
  assert.deepEqual(s.calls, [['chooks', 'answer-marks', '--', text]])
})

test('claim-stop зелёной рамки черновику не даёт, даже когда упал', async () => {
  for (const verdict of [{ kind: 'passed' }, { kind: 'nofact' }, { kind: 'toString' }, {}, { exitCode: 1 }, new Error('timeout')]) {
    const s = session({ verdict })
    await s.step(DRAFT + 'текст')
    assert.match(await s.draw('a', DRAFT + 'текст'), FRAME)
    await s.complete()
    assert.match(await s.draw('a', DRAFT + 'текст'), FRAME)
  }
})

test('непроверенный факт: рамка красная и называет его', async () => {
  for (const kind of ['returned', 'unchecked']) {
    const s = session({ verdict: { kind, note: 'Пётр согласовал' } })
    await s.step(DRAFT + 'текст', { turnId: 't' })
    await s.draw('a', DRAFT + 'текст')
    await s.step('Смотрю.', { turnId: 't', toolUses: [{}] })
    assert.match(await s.draw('a', DRAFT + 'текст'), /\n=== НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН.*«Пётр согласовал»/)
    // Итог агента красную пометку не стирает, в том числе в том же событии
    await s.step('Готово.' + CHECKED, { turnId: 't' })
    assert.match(await s.draw('a', DRAFT + 'текст'), /НЕ ОТПРАВЛЯЙ/)
  }
  const s = session({ verdict: { kind: 'returned', note: 'факт' } })
  await s.step(DRAFT + 'текст', { turnId: 't' })
  await s.draw('a', DRAFT + 'текст')
  await s.step('Готово.' + CHECKED, { turnId: 't' })
  assert.match(await s.draw('a', DRAFT + 'текст'), /НЕ ОТПРАВЛЯЙ/)
})

test('итог агента: прежние черновики отсылают к нему, новый текст зеленеет после claim-stop', async () => {
  const s = session()
  const ready = READY + 'текст' + CHECKED
  await s.step(DRAFT + 'один')
  await s.draw('a', DRAFT + 'один')
  await s.complete()
  await s.step(DRAFT + 'два')
  await s.draw('b', DRAFT + 'два')
  await s.complete()
  await s.step(ready)
  assert.match(await s.draw('c', ready), /^=== ТЕКСТ ПРОВЕРЕН === СВЕРЯЮ ФАКТЫ/)
  for (const [id, text] of [['a', 'один'], ['b', 'два']]) assert.match(await s.draw(id, DRAFT + text), /\n=== ПРОВЕРКА ЗАКОНЧЕНА, ИТОГ НИЖЕ ===/)
  await s.complete()
  assert.match(await s.draw('c', ready), /\n=== ПРОВЕРЕНО ===/)
  assert.deepEqual(s.state.get('waiting'), [])
})

test('итог без нового текста не зеленит черновик: с той же строкой пишут и «не отправляй»', async () => {
  const s = session()
  await s.step(DRAFT + 'текст')
  await s.draw('a', DRAFT + 'текст')
  await s.complete()
  await s.step('Не отправляй.' + CHECKED)
  await s.complete()
  assert.match(await s.draw('a', DRAFT + 'текст'), /ПРОВЕРКА ЗАКОНЧЕНА, ИТОГ НИЖЕ/)
  assert.equal(await s.draw('b', 'Не отправляй.' + CHECKED), 'Не отправляй.' + CHECKED)
})

test('«текст проверен» без номера, с непроверенным фактом и рядом с черновиком зелёным не бывает', async () => {
  const cases = [
    [READY + 'текст', { kind: 'passed' }, /НЕТ НОМЕРА ПРОВЕРКИ/],
    [READY + 'текст' + CHECKED, { kind: 'returned', note: 'факт' }, /НЕ ОТПРАВЛЯЙ.*«факт»/],
    [READY + 'текст ' + DRAFT + 'ещё' + CHECKED, { kind: 'passed' }, FRAME],
  ]
  for (const [text, verdict, want] of cases) {
    const s = session({ verdict })
    await s.step(text)
    await s.draw('a', text)
    await s.complete()
    assert.match(await s.draw('a', text), want)
    assert.doesNotMatch(await s.draw('a', text), /=== ПРОВЕРЕНО/)
  }
})

test('итог в одном ответе с новым черновиком закрывает только прежний', async () => {
  const s = session()
  const next = DRAFT + 'два' + CHECKED
  await s.step(DRAFT + 'один')
  await s.draw('a', DRAFT + 'один')
  await s.complete()
  await s.step(next)
  await s.complete()
  assert.match(await s.draw('a', DRAFT + 'один'), /ИТОГ НИЖЕ/)
  assert.match(await s.draw('b', next), FRAME)
  assert.equal(s.state.get('waiting').length, 1)
})

test('два одинаковых черновика: у каждого своя рамка', async () => {
  const s = session({ verdict: { kind: 'unchecked' } })
  await s.step(DRAFT, { turnId: 'one' })
  await s.draw('old', DRAFT)
  await s.complete()
  await s.step(DRAFT, { turnId: 'two', during: async () => assert.equal(await s.draw('new', DRAFT), DRAFT) })
  assert.match(await s.draw('new', DRAFT), FRAME)
  assert.match(await s.draw('old', DRAFT), /НЕ ОТПРАВЛЯЙ/)
  // После перезагрузки мода неизвестно, чья пометка чья: чужая не приписывается
  s.load()
  assert.equal(await s.draw('old', DRAFT), DRAFT)
})

test('исход спрашивается у своей сессии с конца ответа, один раз', async () => {
  const s = session()
  s.tick(5000)
  await s.step(DRAFT)
  s.tick(9000)
  await s.complete({ agentId: 'x' })
  await s.complete()
  await s.complete()
  assert.deepEqual(s.calls.slice(1), [['chooks', 'claim-verdict', '--session', 's', '--since-ms', '1766587205000']])
  assert.equal(s.state.get('open'), null)
})

test('прерванный ход не выглядит проверкой, но итог агента его закрывает', async () => {
  const s = session()
  await s.step(DRAFT)
  await s.draw('a', DRAFT)
  await s.complete({ isAborted: true })
  assert.match(await s.draw('a', DRAFT), /ХОД ПРЕРВАН/)
  await s.step('Готово.' + CHECKED)
  assert.match(await s.draw('a', DRAFT), /ИТОГ НИЖЕ/)
})

test('сбой записи итога повторяется, после двух пометку сменит следующее событие', async () => {
  for (const left of [1, 2]) {
    const s = session({ verdict: { kind: 'unchecked' } })
    await s.step(DRAFT)
    await s.draw('a', DRAFT)
    s.failSet.left = left
    await s.complete()
    s.failSet.left = 0
    if (left === 2) {
      assert.match(await s.draw('a', DRAFT), FRAME)
      await s.step('Смотрю.', { toolUses: [{}] })
    }
    assert.match(await s.draw('a', DRAFT), /НЕ ОТПРАВЛЯЙ/)
  }
})

test('сбой chooks или записи рамки ответ не срывает', async () => {
  const broken = session({ marksFail: true })
  await broken.step(DRAFT)
  assert.equal(await broken.draw('a', DRAFT), DRAFT)
  const s = session()
  s.failSet.left = 2
  await s.step(DRAFT)
  assert.equal(await s.draw('a', DRAFT), DRAFT)
})

test('запоздавший итог прежнего черновика не стирает следующий', async () => {
  const s = session({ verdict: { kind: 'unchecked' } })
  await s.step(DRAFT + 'один', { turnId: 't' })
  await s.draw('a', DRAFT + 'один')
  let wake
  s.slowOnce(new Promise((resolve) => { wake = resolve }))
  const late = s.step('', { turnId: 't' })
  await s.complete({ isAborted: true })
  await s.step(DRAFT + 'два', { turnId: 'u' })
  await s.draw('b', DRAFT + 'два')
  wake()
  await late
  await s.complete()
  assert.match(await s.draw('b', DRAFT + 'два'), /НЕ ОТПРАВЛЯЙ/)
})

test('мод перезагружен посреди проверки: рамка остаётся и сменяется', async () => {
  const s = session({ verdict: { kind: 'unchecked' } })
  await s.step(DRAFT)
  await s.draw('a', DRAFT)
  s.load()
  assert.match(await s.draw('a', DRAFT), FRAME)
  await s.complete()
  assert.match(await s.draw('a', DRAFT), /НЕ ОТПРАВЛЯЙ/)
})

test('classic.Stop не оборачивается: иначе ответа нет в транскрипте до конца хуков', () => {
  assert.deepEqual(Object.keys(session().hooks).sort(), ['turn.complete', 'turn.step', 'ui.render'])
})

// С адресом в переменной Claude Code мод не загружает, а подставной $ его принимает
test('адрес состояния записан в самом вызове', () => {
  const source = readFileSync(new URL('./register.js', import.meta.url), 'utf8')
  const calls = source.match(/\$\.state\.\w+\(.*/g)
  assert.ok(calls.length >= 8)
  for (const call of calls) assert.match(call, /^\$\.state\.(get|set)\(\{ plugin: 'answer-draft', key: '\w+'/)
})

test('keyOf, redOf, withMark', () => {
  assert.equal(keyOf(' а\n б '), keyOf('а б'))
  assert.equal(new Set(['Готово.', 'Готово', 'аб', 'ба', ''].map(keyOf)).size, 5)
  assert.match(keyOf(''), /^[0-9a-f]{16}$/)
  assert.equal(redOf({ kind: 'marked' }), undefined)
  assert.equal(redOf({ kind: 'unchecked', note: 'я'.repeat(500) }).note.length, 120)
  let marks
  for (let step = 1; step <= 20; step++) marks = withMark(marks, { step, kind: 'checking' })
  assert.deepEqual([marks.length, marks[0].step], [8, 13])
  assert.equal(withMark(marks, { step: 20, kind: 'returned' }).length, 8)
})
