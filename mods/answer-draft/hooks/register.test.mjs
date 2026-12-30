import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { frameOf, isVersion, keyOf, factOf, register, resolve, withMark, without, wordsOf } from './register.js'

const DRAFT = 'ЧЕРНОВИК, НА ПРОВЕРКЕ: '
const READY = 'ТЕКСТ ПРОВЕРЕН: '
const CLEAN = 'ПРОВЕРЕНО БЕЗ ПРАВОК: '
const DROPPED = 'ЧЕРНОВИК СНЯТ: '
const UPHELD = 'ПОДТВЕРДИЛОСЬ: '
const CHECKED = ' Проверил: a1234567'

// Ответ chooks answer-marks; адресата тесты пишут в угловых скобках: DRAFT + '<Маша> текст'
function answerMarks(answer) {
  const kinds = { [DRAFT]: 'draft', [READY]: 'fixed', [CLEAN]: 'clean', [DROPPED]: 'dropped', [UPHELD]: 'confirmed' }
  if (/\n(`|Проверил)/.test(answer)) return blockMarks(answer)
  const parts = answer.split(/(ЧЕРНОВИК, НА ПРОВЕРКЕ: |ТЕКСТ ПРОВЕРЕН: |ПРОВЕРЕНО БЕЗ ПРАВОК: |ЧЕРНОВИК СНЯТ: |ПОДТВЕРДИЛОСЬ: )/)
  const marks = []
  for (let i = 1; i < parts.length; i += 2) {
    marks.push({ kind: kinds[parts[i]], to: parts[i + 1].match(/^<(.*?)>/)?.[1] ?? '', checked: parts[i + 1].includes(CHECKED), ...(parts[i] === UPHELD && { facts: (parts[i + 1].match(/^([\d, и]+) —/)?.[1].match(/\d+/g) ?? []).map(Number) }) })
  }
  const has = (kind) => marks.some((m) => m.kind === kind)
  return { draft: has('draft'), verified: has('fixed'), checked: answer.includes(CHECKED), marks }
}

// То же для ответа, как его пишет агент: пометка с адресатом своей строкой, под ней
// абзацы текста в коде. За словом «неясно» границы текста chooks не отдаёт
function blockMarks(answer) {
  const kinds = { 'ЧЕРНОВИК, НА ПРОВЕРКЕ': 'draft', 'ТЕКСТ ПРОВЕРЕН': 'fixed', 'ПРОВЕРЕНО БЕЗ ПРАВОК': 'clean', 'ЧЕРНОВИК СНЯТ': 'dropped' }
  const marks = []
  const texts = []
  for (const [block, kind, to, code = '', review] of answer.matchAll(/^(ЧЕРНОВИК, НА ПРОВЕРКЕ|ТЕКСТ ПРОВЕРЕН|ПРОВЕРЕНО БЕЗ ПРАВОК|ЧЕРНОВИК СНЯТ): (.*)((?:\n`.*`)+)?(\nПроверил: a1234567)?/gm)) {
    if (code) texts.push({ mark: marks.length, text: code.replaceAll('`', '').trim(), block: answer.includes('неясно') ? '' : block })
    marks.push({ kind: kinds[kind], to, checked: review !== undefined })
  }
  const has = (kind) => marks.some((m) => m.kind === kind)
  return { draft: has('draft'), verified: has('fixed'), checked: marks.some((m) => m.checked), marks, texts }
}

function session({ verdict = { kind: 'passed' }, marksFail = false, isOldChooks = false } = {}) {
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
  const wraps = []
  let turn
  const $ = {
    state: {
      get: async (r) => ({ value: moment.get(r.id ?? r.key), version: moment.get('version ' + (r.id ?? r.key)) ?? 0 }),
      set: async (r, v, { ifVersion } = {}) => {
        if (failSet.left-- > 0 || r.key === failSet.key) throw new Error('set')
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
        return { exitCode: 0, stdout: JSON.stringify({ ...answerMarks(argv[3]), ...(isOldChooks && { marks: undefined }) }) }
      }
      const wait = slow
      slow = undefined
      await wait
      if (verdict instanceof Error) throw verdict
      if (verdict.exitCode) return { stderr: 'нет', stdout: '{"kind":"passed"}', ...verdict }
      return { exitCode: 0, stdout: JSON.stringify(verdict) }
    } },
    ui: { log() {}, resolve: () => ({ Box: (p) => p.children.join('\n'), Text: (p) => { colors.push(p.color); wraps.push(p.wrap); return p.children[0] } }) },
  }
  const draw = (requestId, text) => { colors.length = 0; return drawing(requestId, text) }
  const drawing = (requestId, text) => hooks['ui.render']($, { requestId, props: { text } }, async (e) => e.props.text)
  return {
    draw,
    color: () => [...new Set(colors)].join(),
    wraps: () => wraps,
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

const GREEN = /=== ПРОВЕРЕНО: [^=]+ ===/
const REPLACED = /\n=== ВОЗВРАЩЁН, ИТОГ НИЖЕ: [^=]+ ===/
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
    for (const [later, want, color] of [[{ kind: 'returned', note: 'факт' }, /СВЕРЯЮ ФАКТ.*«факт»/, 'yellow'], [{ kind: 'passed' }, GREEN, 'green']]) {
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

test('сбой записи итога на черновике: повтор, затем следующий ответ с пометкой', async () => {
  for (const left of [1, 2]) {
    const s = session()
    await s.step(DRAFT)
    await s.draw('a', DRAFT)
    await s.complete()
    s.failSet.left = left
    await s.step(CLEAN + CHECKED)
    s.failSet.left = 0
    if (left === 2) {
      assert.match(await s.draw('a', DRAFT), FRAME)
      await s.step(DRAFT + 'другой')
    }
    assert.match(await s.draw('a', DRAFT), GREEN)
  }
})

test('девятый черновик не вытесняет первый, пометка неизвестного вида не рисуется', async () => {
  const s = session()
  const text = (i) => `${DRAFT}<Имя ${i}> текст`
  for (let i = 0; i < 9; i++) {
    await s.step(text(i))
    await s.draw('m' + i, text(i))
    await s.complete()
  }
  await s.step(CLEAN + '<Имя 0>' + CHECKED)
  assert.match(await s.draw('m0', text(0)), GREEN)
  assert.match(await s.draw('m8', text(8)), FRAME)
  s.state.set(keyOf(text(0)), [{ step: text(0) + ':0', kind: 'nofact', at: '', note: '' }])
  assert.equal(await s.draw('m0', text(0)), text(0))
})

const FRAME = /\n=== ЧЕРНОВИК === НА ПРОВЕРКЕ/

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

test('непроверенный факт: рамка называет его и красная, только когда итога уже не будет', async () => {
  for (const kind of ['returned', 'unchecked']) {
    const s = session({ verdict: { kind, note: 'Пётр согласовал' } })
    await s.step(DRAFT + 'текст', { turnId: 't' })
    await s.draw('a', DRAFT + 'текст')
    await s.step('Смотрю.', { turnId: 't', toolUses: [{}] })
    const label = kind === 'returned' ? 'СВЕРЯЮ ФАКТ, ИТОГ НИЖЕ' : 'НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН'
    assert.match(await s.draw('a', DRAFT + 'текст'), new RegExp(`\\n=== ${label}: .*«Пётр согласовал»`))
    assert.equal(s.color(), kind === 'returned' ? 'yellow' : 'red')
    // Возврат агент видел и ответил на него итогом. О факте, который остался
    // непроверенным после возврата, ему не сообщали: красная остаётся
    await s.step(CLEAN + CHECKED, { turnId: 't' })
    const after = await s.draw('a', DRAFT + 'текст')
    assert.match(after, kind === 'returned' ? GREEN : /НЕ ОТПРАВЛЯЙ/)
    assert.equal(after.includes('Пётр'), kind === 'unchecked')
  }
  const s = session({ verdict: { kind: 'returned', note: 'факт' } })
  await s.step(DRAFT + 'текст', { turnId: 't' })
  await s.draw('a', DRAFT + 'текст')
  // Без номера проверки ответ на возврат рамку не меняет
  await s.step(CLEAN + '<Маша>', { turnId: 't' })
  assert.match(await s.draw('a', DRAFT + 'текст'), /СВЕРЯЮ ФАКТ/)
  await s.step(CLEAN + '<Маша>' + CHECKED, { turnId: 't' })
  assert.match(await s.draw('a', DRAFT + 'текст'), GREEN)
})

test('исправлен: прежняя рамка красная, у нового текста зелёная после claim-stop', async () => {
  const s = session()
  const [masha, oleg] = [DRAFT + '<Маша> один', DRAFT + '<Олег> два']
  const ready = READY + '<Маша> исправлено' + CHECKED
  for (const text of [masha, oleg]) {
    await s.step(text)
    await s.draw(text, text)
    await s.complete()
  }
  await s.step(ready)
  assert.match(await s.draw('c', ready), /\n=== ТЕКСТ ПРОВЕРЕН === СВЕРЯЮ ФАКТЫ/)
  assert.match(await s.draw(masha, masha), REPLACED)
  assert.equal(s.color(), 'red')
  // Чужой итог второго адресата не трогает
  assert.match(await s.draw(oleg, oleg), FRAME)
  await s.complete()
  assert.match(await s.draw('c', ready), GREEN)
  assert.equal(s.state.get('waiting').length, 1)
})

test('голая «Проверил: <id>» рамку не меняет, а поздний итог меняет', async () => {
  const s = session()
  const text = DRAFT + '<Маша> текст'
  await s.step(text)
  await s.draw('a', text)
  await s.complete()
  await s.step('Не отправляй.' + CHECKED)
  await s.complete()
  assert.match(await s.draw('a', text), FRAME)
  assert.equal(await s.draw('b', 'Не отправляй.' + CHECKED), 'Не отправляй.' + CHECKED)
  // Пометка без номера проверки — тоже не итог
  await s.step(CLEAN + '<Маша>')
  assert.match(await s.draw('a', text), FRAME)
  await s.step(CLEAN + '<Маша>' + CHECKED)
  assert.match(await s.draw('a', text), GREEN)
})

test('без правок: черновик зеленеет на месте, текст не повторён', async () => {
  const s = session()
  const text = DRAFT + '<Маша> текст'
  const result = CLEAN + '<маша>' + CHECKED
  await s.step(text)
  await s.draw('a', text)
  await s.complete()
  await s.step(result)
  assert.match(await s.draw('a', text), /^ЧЕРНОВИК, НА ПРОВЕРКЕ: <Маша> текст\n=== ПРОВЕРЕНО: Маша === \d\d:\d\d ===$/)
  assert.equal(s.color(), 'green')
  await s.complete()
  assert.match(await s.draw('b', result), /\n=== ПРОВЕРЕНО: Маша === \d\d:\d\d ===$/)
  assert.deepEqual(s.state.get('waiting'), [])
})

test('два черновика в одном ответе: зелёная, когда без правок прошли оба', async () => {
  const both = DRAFT + '<Маша> один ' + DRAFT + '<Олег> два'
  const cases = [
    [[CLEAN + '<Маша>' + CHECKED], FRAME],
    [[CLEAN + '<Маша>' + CHECKED, CLEAN + '<Олег>' + CHECKED], GREEN],
    [[CLEAN + '<Маша>' + CHECKED + ' ' + CLEAN + '<Олег>' + CHECKED], GREEN],
    [[CLEAN + '<Маша>' + CHECKED, READY + '<Олег> новый' + CHECKED], REPLACED],
    [[CLEAN + '<Пётр>' + CHECKED], FRAME],
    [[CLEAN + CHECKED], FRAME],
  ]
  for (const [answers, want] of cases) {
    const s = session()
    await s.step(both)
    await s.draw('a', both)
    await s.complete()
    for (const answer of answers) {
      await s.step(answer)
      await s.complete()
    }
    assert.match(await s.draw('a', both), want, answers.join())
  }
})

test('две версии одному адресату: зеленеет только последняя', async () => {
  const s = session()
  const [first, second] = [DRAFT + '<Маша> один', DRAFT + '<Маша> два']
  for (const text of [first, second]) {
    await s.step(text)
    await s.draw(text, text)
    await s.complete()
  }
  assert.match(await s.draw(first, first), /ЕСТЬ НОВАЯ ВЕРСИЯ/)
  assert.equal(s.color(), 'yellow')
  await s.step(CLEAN + '<Маша>' + CHECKED)
  assert.match(await s.draw(first, first), /ЕСТЬ НОВАЯ ВЕРСИЯ/)
  assert.match(await s.draw(second, second), GREEN)
})

test('адресат не назван у черновика или у итога: годится, пока ждёт один черновик', async () => {
  for (const [text, result] of [[DRAFT + 'текст', CLEAN + '<Маша>'], [DRAFT + '<Маша> текст', CLEAN]]) {
    const s = session()
    await s.step(text)
    await s.draw('a', text)
    await s.complete()
    await s.step(result + CHECKED)
    assert.match(await s.draw('a', text), GREEN)
  }
})

test('снятый черновик красный и не ждёт, второй зеленеет', async () => {
  const s = session()
  const [masha, oleg] = [DRAFT + '<Маша> один', DRAFT + '<Олег> два']
  for (const text of [masha, oleg]) {
    await s.step(text)
    await s.draw(text, text)
    await s.complete()
  }
  await s.step(DROPPED + '<Маша>' + CHECKED)
  assert.match(await s.draw(masha, masha), REPLACED)
  assert.equal(s.state.get('waiting').length, 1)
  await s.step(CLEAN + '<Олег>' + CHECKED)
  assert.match(await s.draw(masha, masha), REPLACED)
  assert.match(await s.draw(oleg, oleg), GREEN)
})

test('сверка фактов не прошла: «без правок» зелёной рамки не даёт', async () => {
  const text = DRAFT + '<Маша> текст'
  const cases = [
    [{ kind: 'failed' }, false, /ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН/, 'yellow'],
    [new Error('timeout'), false, /ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН/, 'yellow'],
    [{ kind: 'passed' }, true, /НЕ ПРОВЕРЕНО, ХОД ПРЕРВАН/, 'yellow'],
    [{ kind: 'unchecked', note: 'факт' }, false, /НЕ ОТПРАВЛЯЙ.*«факт»/, 'red'],
  ]
  for (const [verdict, isAborted, want, color] of cases) {
    const s = session({ verdict })
    await s.step(text)
    await s.draw('a', text)
    await s.complete({ isAborted })
    await s.step(CLEAN + '<Маша>' + CHECKED)
    assert.match(await s.draw('a', text), want)
    assert.equal(s.color(), color)
  }
  // Исход прочитан со второго раза, в том же событии, что и итог агента
  const late = session({ verdict: new Error('timeout') })
  await late.step(text)
  await late.draw('a', text)
  await late.complete()
  late.verdict({ kind: 'nofact' })
  await late.step(CLEAN + '<Маша>' + CHECKED)
  assert.match(await late.draw('a', text), GREEN)
})

test('ожидающие, записанные прежней версией мода, получают итог', async () => {
  const s = session()
  await s.step(DRAFT)
  await s.draw('a', DRAFT)
  await s.complete()
  s.state.set('waiting', s.state.get('waiting').map(({ id, step }) => ({ id, step })))
  await s.step(CLEAN + '<Маша>' + CHECKED)
  assert.match(await s.draw('a', DRAFT), GREEN)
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
  const next = CLEAN + '<Маша>' + CHECKED + ' ' + DRAFT + '<Маша> два'
  await s.step(DRAFT + '<Маша> один')
  await s.draw('a', DRAFT + '<Маша> один')
  await s.complete()
  await s.step(next)
  await s.complete()
  assert.match(await s.draw('a', DRAFT + '<Маша> один'), GREEN)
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

test('прерванный ход не выглядит проверкой, но исправленный текст его закрывает', async () => {
  const s = session()
  await s.step(DRAFT)
  await s.draw('a', DRAFT)
  await s.complete({ isAborted: true })
  assert.match(await s.draw('a', DRAFT), /ХОД ПРЕРВАН/)
  await s.step(READY + 'новый' + CHECKED)
  assert.match(await s.draw('a', DRAFT), REPLACED)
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

test('keyOf, factOf, withMark', () => {
  assert.equal(keyOf(' а\n б '), keyOf('а б'))
  assert.equal(new Set(['Готово.', 'Готово', 'аб', 'ба', ''].map(keyOf)).size, 5)
  assert.match(keyOf(''), /^[0-9a-f]{16}$/)
  assert.equal(factOf({ kind: 'marked' }), undefined)
  assert.equal(factOf({ kind: 'unchecked', note: 'я'.repeat(500) }).note.length, 120)
  let marks
  for (let step = 1; step <= 20; step++) marks = withMark(marks, { step, kind: 'checking' })
  assert.deepEqual([marks.length, marks[0].step], [8, 13])
  assert.equal(withMark(marks, { step: 20, kind: 'returned' }).length, 8)
})

test('resolve, frameOf: спорный итог не достаётся никому', () => {
  const two = [{ drafts: [{ to: '' }] }, { drafts: [{ to: 'Маша' }] }]
  resolve(two, [{ kind: 'clean', to: '' }])
  assert.deepEqual(two.flatMap((w) => w.drafts).map((d) => d.result), [undefined, undefined])
  resolve(two, [{ kind: 'clean', to: 'Маша.' }, { kind: 'fixed', to: '' }])
  assert.deepEqual(two.flatMap((w) => w.drafts).map((d) => d.result), ['fixed', 'clean'])
  const one = [{ drafts: [{ to: '' }] }]
  resolve(one, [{ kind: 'clean', to: 'Маша' }, { kind: 'clean', to: 'Олег' }])
  assert.equal(one[0].drafts[0].result, undefined)
  assert.equal(frameOf([{ result: 'clean' }, { result: 'stale' }], { kind: 'checking', facts: true }), 'stale')
  assert.equal(frameOf([{ result: 'fixed' }], { kind: 'returned' }), 'replaced')
  assert.equal(frameOf([{ result: 'fixed' }], { kind: 'unchecked' }), undefined)
})

test('прежний chooks без marks: черновик остаётся жёлтым, проверенный текст зеленеет', async () => {
  const s = session({ isOldChooks: true })
  await s.step(DRAFT + '<Маша> текст')
  await s.draw('a', DRAFT + '<Маша> текст')
  await s.complete()
  await s.step(FULL)
  await s.draw('b', FULL)
  await s.complete()
  assert.match(await s.draw('a', DRAFT + '<Маша> текст'), FRAME)
  assert.match(await s.draw('b', FULL), GREEN)
  assert.equal(frameOf([], { kind: 'checking', facts: true }), undefined)
})

test('номер под чужим итогом исправленный текст не зеленит', async () => {
  const s = session()
  const text = CLEAN + '<Маша>' + CHECKED + ' ' + READY + '<Олег> текст'
  await s.step(text)
  await s.draw('a', text)
  await s.complete()
  assert.match(await s.draw('a', text), /НЕТ НОМЕРА ПРОВЕРКИ/)
})

test('мод перезагружен, пока черновик ждал: прежний ответ перерисован уже при новом запросе', async () => {
  const s = session()
  const text = DRAFT + '<Маша> текст'
  await s.step(text)
  await s.draw('a', text)
  await s.complete()
  s.load()
  await s.step(CLEAN + '<Маша>' + CHECKED)
  assert.match(await s.draw('a', text), GREEN)
  // Такой же новый текст берёт свою рамку, как только она есть
  await s.step(text)
  assert.match(await s.draw('b', text), FRAME)
})

test('уточнение после имени адресата итогу не мешает, а разные уточнения различает', async () => {
  const s = session()
  const text = DRAFT + '<Маша> текст'
  await s.step(text)
  await s.draw('a', text)
  await s.complete()
  await s.step(CLEAN + '<Маша** (версия с итогом 35 ч)>' + CHECKED)
  assert.match(await s.draw('a', text), GREEN)

  const waiting = () => [{ drafts: [{ to: 'Маша (письмо)' }, { to: 'Маша (чат)' }] }]
  const two = waiting()
  resolve(two, [{ kind: 'clean', to: 'Маша (письмо)' }])
  assert.deepEqual(two[0].drafts.map((d) => d.result), ['clean', undefined])
  const other = waiting()
  resolve(other, [{ kind: 'clean', to: 'Маша (почта)' }])
  assert.deepEqual(other[0].drafts.map((d) => d.result), [undefined, undefined])
  // Итог без уточнения подходит обоим: чей он, не узнать
  const vague = waiting()
  resolve(vague, [{ kind: 'clean', to: 'Маша' }])
  assert.deepEqual(vague[0].drafts.map((d) => d.result), [undefined, undefined])
})

test('рамка — одна строка под текстом при любой пометке', async () => {
  // Верх длинного текста уже за экраном: сдвиг печатает строку на границе дважды
  const kinds = ['checking', 'comparing', 'passed', 'unnumbered', 'resumed', 'unread', 'replaced', 'stale', 'returned', 'unchecked', 'aborted']
  for (const kind of kinds) {
    const s = session()
    await s.step(DRAFT + 'текст')
    await s.draw('a', DRAFT + 'текст')
    const [own] = s.state.get(keyOf(DRAFT + 'текст'))
    s.state.set(keyOf(DRAFT + 'текст'), [{ ...own, kind, note: 'длинное примечание '.repeat(9) }])
    const [text, ...frame] = (await s.draw('a', DRAFT + 'текст')).split('\n')
    assert.equal(text, DRAFT + 'текст', kind)
    assert.equal(frame.length, 1, kind)
    // Длинное примечание режется по ширине, а не переносится
    assert.deepEqual([...new Set(s.wraps())], ['truncate-end'], kind)
  }
})

test('возвращённый «текст проверен» зеленеет на месте по итогу своему адресату', async () => {
  const text = READY + '<Анна> текст' + CHECKED
  const returned = async () => {
    const s = session({ verdict: { kind: 'returned', note: 'факт' } })
    await s.step(text, { turnId: 't' })
    await s.draw('a', text)
    return s
  }
  // Ответ на возврат в том же ходе и в следующем
  for (const turnId of ['t', 'u']) {
    const s = await returned()
    if (turnId === 'u') await s.complete()
    await s.step('Сверил с записью. ' + CLEAN + '<Анна>' + CHECKED, { turnId })
    assert.match(await s.draw('a', text), GREEN)
    assert.equal(s.color(), 'green')
    assert.equal(s.state.get('waiting').length, 0)
  }
  // Без номера проверки, о другом адресате, без нужной строки
  for (const [other, want] of [[CLEAN + '<Анна>', /СВЕРЯЮ ФАКТ/], [CLEAN + '<Иван>' + CHECKED, /НЕ ОТПРАВЛЯЙ/], ['Подтверждено.' + CHECKED, /НЕ ОТПРАВЛЯЙ/]]) {
    const s = await returned()
    await s.step(other, { turnId: 't' })
    assert.match(await s.draw('a', text), want, other)
  }
  // Факт не подтвердился и во втором ответе: агент о нём не знает
  const s = session({ verdict: { kind: 'unchecked', note: 'факт' } })
  await s.step(text, { turnId: 't' })
  await s.draw('a', text)
  await s.complete()
  await s.step(CLEAN + '<Анна>' + CHECKED, { turnId: 'u' })
  assert.match(await s.draw('a', text), /НЕ ОТПРАВЛЯЙ/)
})

test('возвращённый «текст проверен» не теряет ждущий черновик', async () => {
  const s = session()
  const draft = DRAFT + '<Маша> текст'
  const ready = READY + '<Анна> текст' + CHECKED
  await s.step(draft)
  await s.draw('a', draft)
  await s.complete()
  s.verdict({ kind: 'returned', note: 'факт' })
  await s.step(ready, { turnId: 't' })
  await s.draw('b', ready)
  await s.step(CLEAN + '<Маша>' + CHECKED + ' ' + CLEAN + '<Анна>' + CHECKED, { turnId: 't' })
  assert.match(await s.draw('a', draft), GREEN)
  assert.match(await s.draw('b', ready), GREEN)
})

// Ответ вернули только из-за времени рядом с текстом: ход идёт дальше, а сам текст проверен
test('возврат из-за времени рядом с текстом рамку не желтит', async () => {
  for (const [late, want] of [[true, 'green'], [undefined, 'yellow']]) {
    const s = session({ verdict: { kind: 'nofact', late } })
    await s.step(FULL, { turnId: 't' })
    await s.draw('a', FULL)
    await s.step('Это срок, а не время проверки.', { turnId: 't' })
    await s.draw('a', FULL)
    assert.equal(s.color(), want, `late ${late}`)
  }
})

// Рамку, ушедшую за верх экрана, терминал не перерисовывает: пользователь видит
// итог только у свежего ответа
const lineOf = (label, to) => new RegExp(`\\n=== ${label}: ${to} === \\d\\d:\\d\\d ===`)

test('итог без текста: у самого ответа строка с адресатом', async () => {
  const text = DRAFT + '<Маша> текст'
  const result = CLEAN + '<Маша>' + CHECKED
  const cases = [
    [{ kind: 'passed' }, result, 'ПРОВЕРЕНО', 'green'],
    [{ kind: 'returned', note: 'факт' }, result, 'ПРОВЕРЕНО', 'green'],
    [{ kind: 'unchecked', note: 'факт' }, result, 'НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', 'red'],
    [{ kind: 'failed' }, result, 'ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН', 'yellow'],
    [{ kind: 'passed' }, CLEAN + '<Маша>', 'НЕТ НОМЕРА ПРОВЕРКИ, ТЕКСТ СЧИТАЙ ЧЕРНОВИКОМ', 'yellow'],
  ]
  for (const [verdict, answer, label, color] of cases) {
    const s = session({ verdict })
    await s.step(text, { turnId: 't' })
    await s.draw('a', text)
    await s.step('Проверил по коду.', { turnId: 't' })
    await s.complete()
    s.verdict({ kind: 'nofact' })
    await s.step(answer, { turnId: 'u' })
    assert.match(await s.draw('b', answer), lineOf(label, 'Маша'))
    assert.equal(s.color(), color)
    await s.complete()
    assert.match(await s.draw('b', answer), lineOf(label, 'Маша'))
  }
})

test('повторный итог и итог неизвестному адресату видны у ответа', async () => {
  for (const first of [DRAFT + '<Маша> текст', READY + '<Маша> текст' + CHECKED]) {
    const s = session()
    await s.step(first)
    await s.draw('a', first)
    await s.complete()
    for (const [id, said] of [['b', ''], ['c', 'Ещё раз. ']]) {
      await s.step(said + CLEAN + '<Маша>' + CHECKED)
      assert.match(await s.draw(id, said + CLEAN + '<Маша>' + CHECKED), lineOf('ПРОВЕРЕНО', 'Маша'))
      assert.equal(s.color(), 'green')
    }
    const other = CLEAN + '<Олег>' + CHECKED
    await s.step(other)
    assert.match(await s.draw('d', other), lineOf('ТЕКСТ С ЭТИМ АДРЕСАТОМ НЕ НАЙДЕН', 'Олег'))
    assert.equal(s.color(), 'yellow')
    // Новая версия ещё не проверена: прежняя зелёная к ней не относится
    await s.step(DRAFT + '<Маша> новый', { turnId: 'n' })
    s.verdict({ kind: 'failed' })
    await s.complete()
    await s.step(CLEAN + '<Маша>' + CHECKED + ' ')
    assert.doesNotMatch(await s.draw('e', CLEAN + '<Маша>' + CHECKED + ' '), /=== ПРОВЕРЕНО/)
  }
})

test('снятый и исправленный тексты прежней зелёной не дают', async () => {
  const s = session()
  await s.step(DRAFT + '<Маша> текст')
  await s.complete()
  await s.step(CLEAN + '<Маша>' + CHECKED)
  await s.step(DROPPED + '<Маша>' + CHECKED)
  const again = 'Итог. ' + CLEAN + '<Маша>' + CHECKED
  await s.step(again)
  assert.match(await s.draw('b', again), lineOf('ТЕКСТ С ЭТИМ АДРЕСАТОМ НЕ НАЙДЕН', 'Маша'))
})

test('проверенный текст вернул другой Stop-хук: итог зеленит его и виден внизу', async () => {
  const text = READY + '<Маша> один ' + READY + '<Олег> два' + CHECKED
  for (const [verdict, label, want, color] of [[{ kind: 'passed' }, 'ПРОВЕРЕНО', GREEN, 'green'], [{ kind: 'failed' }, 'ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН', /НЕ ПОЛУЧЕН/, 'yellow']]) {
    const s = session({ verdict })
    await s.step(text.replace('один ', 'один' + CHECKED + ' '), { turnId: 't' })
    const shown = text.replace('один ', 'один' + CHECKED + ' ')
    await s.draw('a', shown)
    await s.step('Сверяю.', { turnId: 't', toolUses: [{}] })
    assert.match(await s.draw('a', shown), /ОТВЕТ ВОЗВРАЩЁН НА ДОРАБОТКУ/)
    const result = CLEAN + '<Маша>' + CHECKED + ' ' + CLEAN + '<Олег>' + CHECKED
    await s.step(result, { turnId: 't' })
    assert.match(await s.draw('a', shown), want)
    const drawn = await s.draw('b', result)
    for (const to of ['Маша', 'Олег']) assert.match(drawn, lineOf(label, to))
    assert.equal(s.color(), color)
  }
})

test('проверенный текст рядом с новым черновиком: у него своя строка', async () => {
  const text = READY + '<Маша> один' + CHECKED + ' ' + DRAFT + '<Олег> два'
  const s = session()
  await s.step(text, { turnId: 't' })
  assert.match(await s.draw('a', text), lineOf('ТЕКСТ ПРОВЕРЕН === СВЕРЯЮ ФАКТЫ', 'Маша'))
  const height = (await s.draw('a', text)).split('\n').length
  await s.complete()
  const drawn = await s.draw('a', text)
  assert.match(drawn, lineOf('ПРОВЕРЕНО', 'Маша'))
  assert.match(drawn, FRAME)
  assert.equal(drawn.split('\n').length, height)
  await s.step(CLEAN + '<Олег>' + CHECKED)
  assert.match(await s.draw('a', text), GREEN)
  assert.match(await s.draw('a', text), lineOf('ПРОВЕРЕНО', 'Маша'))

  // Ответ вернули: строка ждёт итога своему адресату
  for (const [verdict, label] of [[{ kind: 'returned', note: 'факт' }, 'СВЕРЯЮ ФАКТ, ИТОГ НИЖЕ'], [{ kind: 'nofact' }, 'ОТВЕТ ВОЗВРАЩЁН НА ДОРАБОТКУ, ИТОГ НИЖЕ']]) {
    const r = session({ verdict })
    await r.step(text, { turnId: 't' })
    await r.draw('a', text)
    await r.step('Сверяю.', { turnId: 't', toolUses: [{}] })
    assert.match(await r.draw('a', text), lineOf(label, 'Маша'))
    const result = CLEAN + '<Маша>' + CHECKED
    await r.step(result, { turnId: 't' })
    assert.match(await r.draw('a', text), lineOf('ПРОВЕРЕНО', 'Маша'))
    assert.match(await r.draw('b', result), lineOf('ПРОВЕРЕНО', 'Маша'))
    assert.doesNotMatch(await r.draw('a', text), lineOf('ПРОВЕРЕНО', 'Олег'))
    // Второй итог строку первого не портит
    await r.step(CLEAN + '<Олег>' + CHECKED, { turnId: 't' })
    assert.match(await r.draw('a', text), lineOf('ПРОВЕРЕНО', 'Олег'))
    assert.match(await r.draw('a', text), lineOf('ПРОВЕРЕНО', 'Маша'))
  }
})

test('уточнение адресата через запятую итогу не мешает', async () => {
  const s = session()
  const text = DRAFT + '<Маша, личный чат> текст'
  await s.step(text)
  await s.draw('a', text)
  await s.complete()
  await s.step(CLEAN + '<Маша>' + CHECKED)
  assert.match(await s.draw('a', text), GREEN)
})

test('в том же ответе текст снят или есть новый тому же адресату: голой «ПРОВЕРЕНО» нет', async () => {
  const first = DRAFT + '<Маша> один'
  const cases = [
    [DROPPED + '<Маша>' + CHECKED, undefined],
    [DRAFT + '<Маша> два', lineOf('ПРЕЖНИЙ ТЕКСТ ПРОВЕРЕН', 'Маша')],
    [READY + '<Маша> два' + CHECKED, lineOf('ПРЕЖНИЙ ТЕКСТ ПРОВЕРЕН', 'Маша')],
  ]
  for (const [next, want] of cases) {
    const s = session()
    await s.step(first)
    await s.draw('a', first)
    await s.complete()
    const answer = CLEAN + '<Маша>' + CHECKED + ' ' + next
    await s.step(answer)
    const drawn = await s.draw('b', answer)
    assert.doesNotMatch(drawn, /=== ПРОВЕРЕНО/)
    if (want) assert.match(drawn, want)
    else assert.equal(drawn, answer)
    // Снятие сильнее итога и у рамки самого черновика
    assert.match(await s.draw('a', first), want ? GREEN : REPLACED)
  }
})

test('строка итога о прежнем тексте не меняется вместе с новым текстом тому же адресату', async () => {
  const s = session({ verdict: { kind: 'unchecked', note: 'факт' } })
  const first = DRAFT + '<Маша> один'
  await s.step(first)
  await s.draw('a', first)
  await s.complete()
  s.verdict({ kind: 'passed' })
  const answer = CLEAN + '<Маша>' + CHECKED + ' ' + READY + '<Маша> два' + CHECKED + ' ' + DRAFT + '<Олег> три'
  await s.step(answer)
  await s.draw('b', answer)
  await s.complete()
  const drawn = await s.draw('b', answer)
  assert.match(drawn, lineOf('НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', 'Маша'))
  assert.equal(drawn.match(/=== ПРОВЕРЕНО: Маша/g).length, 1)
})

test('рамка называет, чей текст проверен: ответ под ней проверенным не выглядит', async () => {
  const s = session()
  const text = READY + '<Маша> один' + CHECKED
  await s.step(text)
  assert.match(await s.draw('a', text), lineOf('ТЕКСТ ПРОВЕРЕН === СВЕРЯЮ ФАКТЫ', 'Маша'))
  await s.complete()
  assert.match(await s.draw('a', text), lineOf('ПРОВЕРЕНО', 'Маша'))
  const question = 'Переименовать самим?'
  await s.step(question)
  await s.complete()
  assert.equal(await s.draw('b', question), question)

  // Адресат не назван: рамка всё равно говорит, что проверен текст для людей
  const r = session()
  await r.step(FULL)
  await r.complete()
  assert.match(await r.draw('a', FULL), lineOf('ПРОВЕРЕНО', 'текст для людей'))

  // Запись прежнего мода адресата не хранит
  const old = session()
  const draft = DRAFT + '<Маша> два'
  await old.step(draft)
  await old.draw('a', draft)
  await old.complete()
  old.state.set(keyOf(draft), old.state.get(keyOf(draft)).map(({ to, ...m }) => m))
  await old.step(CLEAN + '<Маша>' + CHECKED)
  assert.match(await old.draw('a', draft), lineOf('ПРОВЕРЕНО', 'текст для людей'))

  // Длинное имя не вытесняет соседнее
  const long = session()
  const both = READY + '<Александра Константиновна Преображенская-Воскресенская из бухгалтерии> один' + CHECKED + ' ' + READY + '<Олег> два' + CHECKED
  await long.step(both)
  await long.complete()
  assert.match(await long.draw('a', both), /=== ПРОВЕРЕНО: Александра [^=]+, Олег === /)

  // Имя остаётся и у красной рамки
  const red = session({ verdict: { kind: 'returned', note: 'факт' } })
  await red.step(text)
  await red.draw('a', text)
  await red.complete()
  assert.match(await red.draw('a', text), lineOf('НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', 'Маша'))
})

const THREE = ['Маша', 'Олег', 'Пётр'].map((to) => READY + '<' + to + '> текст' + CHECKED).join('\n')

test('подтвердилось: одна строка зеленит возвращённый ответ, номера не повторяются', async () => {
  for (const kind of ['returned', 'passed']) {
    const s = session({ verdict: { kind, note: 'факт' } })
    await s.step(THREE, { turnId: 't' })
    await s.draw('a', THREE)
    // passed — ответ вернул другой Stop-хук
    await s.step('Сверяю.', { turnId: 't', toolUses: [{}] })
    assert.doesNotMatch(await s.draw('a', THREE), GREEN)
    const line = UPHELD + 'журнал в 12:05'
    await s.step(line, { turnId: 't' })
    assert.match(await s.draw('a', THREE), /=== ПРОВЕРЕНО: Маша, Олег, Пётр ===/)
    assert.match(await s.draw('b', line), /^ПОДТВЕРДИЛОСЬ: журнал в 12:05\n=== ПРОВЕРЕНО: Маша, Олег, Пётр === \d\d:\d\d ===$/)
    await s.complete()
    assert.match(await s.draw('a', THREE), GREEN)
  }
})

test('подтвердилось: текст без номера, сорванная сверка и чужой ход зелёными не становятся', async () => {
  const line = UPHELD + 'журнал'
  const bare = session({ verdict: { kind: 'returned', note: 'факт' } })
  await bare.step(READY + '<Маша> текст', { turnId: 't' })
  await bare.draw('a', READY + '<Маша> текст')
  await bare.step(line, { turnId: 't' })
  assert.match(await bare.draw('a', READY + '<Маша> текст'), lineOf('НЕТ НОМЕРА ПРОВЕРКИ, ТЕКСТ СЧИТАЙ ЧЕРНОВИКОМ', 'Маша'))
  assert.match(await bare.draw('b', line), lineOf('НЕТ НОМЕРА ПРОВЕРКИ, ТЕКСТ СЧИТАЙ ЧЕРНОВИКОМ', 'Маша'))
  const failed = session({ verdict: { kind: 'failed' } })
  await failed.step(THREE, { turnId: 't' })
  await failed.draw('a', THREE)
  await failed.step(line, { turnId: 't' })
  assert.doesNotMatch(await failed.draw('a', THREE), GREEN)
  assert.doesNotMatch(await failed.draw('b', line), GREEN)
  const other = session({ verdict: { kind: 'unchecked', note: 'факт' } })
  await other.step(THREE, { turnId: 't' })
  await other.draw('a', THREE)
  await other.complete()
  await other.step(line, { turnId: 'u' })
  assert.match(await other.draw('a', THREE), /НЕ ОТПРАВЛЯЙ/)
  assert.equal(await other.draw('b', line), line)
  // Черновик, который ждёт свежего агента, строка не закрывает
  const draft = session()
  await draft.step(DRAFT + '<Маша> текст', { turnId: 't' })
  await draft.draw('a', DRAFT + '<Маша> текст')
  await draft.step(line, { turnId: 't' })
  assert.match(await draft.draw('a', DRAFT + '<Маша> текст'), /НА ПРОВЕРКЕ/)
})

test('подтвердилось рядом с исправленным текстом: он ждёт своей проверки', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт' } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  const answer = UPHELD + 'остальное сверено\n' + DRAFT + '<Олег> новый'
  await s.step(answer, { turnId: 't' })
  assert.match(await s.draw('a', THREE), /ВОЗВРАЩЁН, ИТОГ НИЖЕ/)
  assert.equal(s.color(), 'red')
  assert.match(await s.draw('b', answer), lineOf('ПРЕЖНИЙ ТЕКСТ НЕ ОТПРАВЛЯЙ', 'Олег'))
  assert.match(await s.draw('b', answer), /=== ПРОВЕРЕНО: Маша, Пётр ===/)
  assert.match(await s.draw('b', answer), /НА ПРОВЕРКЕ: Олег/)
})

test('подтвердилось относится только к ответу прямо перед ним', async () => {
  const line = UPHELD + 'журнал'
  for (const between of [READY + '<Анна> текст' + CHECKED, 'Обычный ответ.']) {
    const s = session({ verdict: { kind: 'returned', note: 'факт' } })
    await s.step(THREE, { turnId: 't' })
    await s.draw('a', THREE)
    await s.step(between, { turnId: 't' })
    await s.step(line, { turnId: 't' })
    assert.match(await s.draw('a', THREE), /НЕ ОТПРАВЛЯЙ/, between)
    assert.doesNotMatch(await s.draw('b', line), /Маша/, between)
  }
})

test('подтвердилось рядом с новым текстом, адресат не назван: прежний не зеленеет', async () => {
  for (const [old, fresh] of [['', ''], ['<Маша> ', ''], ['', '<Маша> ']]) {
    const s = session({ verdict: { kind: 'returned', note: 'факт' } })
    const first = READY + old + 'текст' + CHECKED
    await s.step(first, { turnId: 't' })
    await s.draw('a', first)
    await s.step(UPHELD + 'сверено\n' + DRAFT + fresh + 'новый', { turnId: 't' })
    assert.doesNotMatch(await s.draw('a', first), GREEN)
  }
})

test('запись о последнем ответе сорвалась: подтвердилось прежний не зеленит', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт' } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  s.failSet.key = 'last'
  await s.step('Обычный ответ.', { turnId: 't' })
  s.failSet.key = undefined
  await s.step(UPHELD + 'журнал', { turnId: 't' })
  assert.match(await s.draw('a', THREE), /НЕ ОТПРАВЛЯЙ/)
})

test('возврат без ответа по существу: красная и у рамки, и у свежего ответа', async () => {
  const refused = lineOf('НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', 'Маша, Олег, Пётр')
  const s = session({ verdict: { kind: 'returned', note: 'факт' } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  await s.step('Ищу запись.', { turnId: 't', toolUses: [{}] })
  assert.match(await s.draw('a', THREE), /СВЕРЯЮ ФАКТ/)
  await s.step('Проверить нечем.', { turnId: 't' })
  assert.match(await s.draw('a', THREE), refused)
  assert.match(await s.draw('b', 'Проверить нечем.'), refused)
  assert.equal(s.color(), 'red')
  await s.complete()
  // Итог пришёл позже
  await s.step(CLEAN + '<Маша>' + CHECKED + ' ' + CLEAN + '<Олег>' + CHECKED + ' ' + CLEAN + '<Пётр>' + CHECKED, { turnId: 'u' })
  assert.match(await s.draw('a', THREE), GREEN)
})

test('возврат прерван: рамка больше не обещает итога', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт' } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  await s.step('Ищу запись.', { turnId: 't', toolUses: [{}] })
  await s.complete({ isAborted: true })
  assert.match(await s.draw('a', THREE), /НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН/)
  // Рядом с новым черновиком у проверенного текста своя строка
  const mixed = session({ verdict: { kind: 'returned', note: 'факт' } })
  const text = READY + '<Маша> один' + CHECKED + ' ' + DRAFT + '<Олег> два'
  await mixed.step(text, { turnId: 't' })
  await mixed.draw('a', text)
  await mixed.step('Ищу запись.', { turnId: 't', toolUses: [{}] })
  await mixed.complete({ isAborted: true })
  assert.match(await mixed.draw('a', text), lineOf('НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', 'Маша'))
})

test('возвращённый черновик ждёт свежего агента: ответ на возврат его не красит', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт' } })
  const text = DRAFT + '<Маша> текст'
  await s.step(text, { turnId: 't' })
  await s.draw('a', text)
  await s.step('Подтвердилось по журналу.', { turnId: 't' })
  assert.equal(await s.draw('b', 'Подтвердилось по журналу.'), 'Подтвердилось по журналу.')
  await s.complete()
  assert.match(await s.draw('a', text), /СВЕРЯЮ ФАКТ/)
})

// Возврат THREE: у Маши утверждение 1, у Олега 2 и 3, у Петра — ни одного
const FACTS = { kind: 'returned', note: 'факт', facts: [{ claim: 'а', to: ['Маша'] }, { claim: 'б', to: ['Олег'] }, { claim: 'в', to: ['Олег'] }] }

test('подтверждены не все утверждения: зелёный только текст, у которого подтверждены его', async () => {
  for (const [reply, green, red] of [
    ['1 — письмо', 'Маша, Пётр', 'Олег'],
    ['1, 2 — письмо', 'Маша, Пётр', 'Олег'],
    ['письмо в 12:05', 'Пётр', 'Маша, Олег'],
    ['1, 2 и 3 — письмо', 'Маша, Олег, Пётр', undefined],
  ]) {
    const s = session({ verdict: FACTS })
    await s.step(THREE, { turnId: 't' })
    await s.draw('a', THREE)
    await s.step(UPHELD + reply, { turnId: 't' })
    const shown = await s.draw('b', UPHELD + reply)
    assert.match(shown, lineOf('ПРОВЕРЕНО', green), reply)
    if (red) assert.match(shown, lineOf('НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', red), reply)
    else assert.doesNotMatch(shown, /НЕ ОТПРАВЛЯЙ/, reply)
    assert.match(await s.draw('a', THREE), red ? /НЕ ОТПРАВЛЯЙ/ : GREEN, reply)
  }
})

test('тексты сверены не до конца: подтверждения мало для зелёной', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт', partial: true, facts: [{ claim: 'а', to: ['Маша'] }] } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  const line = UPHELD + 'письмо'
  await s.step(line, { turnId: 't' })
  assert.match(await s.draw('b', line), lineOf('ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН', 'Маша, Олег, Пётр'))
  assert.doesNotMatch(await s.draw('a', THREE), GREEN)
  assert.equal(s.color(), 'yellow')
})

test('ошибка подтвердилась: прежний текст красный, пока не готов новый и после', async () => {
  const text = READY + '<Маша> один' + CHECKED
  for (const [reply, last] of [[DRAFT + '<Маша> новый', true], [DROPPED + '<Маша>' + CHECKED, false]]) {
    const s = session({ verdict: { kind: 'returned', note: 'факт' } })
    await s.step(text, { turnId: 't' })
    await s.draw('a', text)
    await s.step('Неверно. ' + reply, { turnId: 't', during: () => s.verdict({ kind: 'passed' }) })
    assert.match(await s.draw('a', text), REPLACED)
    assert.equal(s.color(), 'red')
    assert.match(await s.draw('b', 'Неверно. ' + reply), lineOf('ПРЕЖНИЙ ТЕКСТ НЕ ОТПРАВЛЯЙ', 'Маша'))
    await s.complete()
    if (!last) continue
    const fixed = READY + '<Маша> новый' + CHECKED
    await s.step(fixed, { turnId: 'u' })
    await s.draw('c', fixed)
    await s.complete()
    assert.match(await s.draw('a', text), REPLACED)
    assert.match(await s.draw('c', fixed), GREEN)
  }
})

test('в тексте ничего не нашли: он зелёный и без подтверждения, красный только виновный', async () => {
  const s = session({ verdict: { ...FACTS, facts: [{ claim: 'а', to: ['Маша'] }] } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  const reply = 'Неверно. ' + DRAFT + '<Маша> новый'
  await s.step(reply, { turnId: 't', during: () => s.verdict({ kind: 'passed' }) })
  const shown = await s.draw('b', reply)
  assert.match(shown, lineOf('ПРЕЖНИЙ ТЕКСТ НЕ ОТПРАВЛЯЙ', 'Маша'))
  assert.doesNotMatch(shown, /ФАКТ НЕ ПРОВЕРЕН/)
  assert.match(shown, lineOf('ПРОВЕРЕНО', 'Олег, Пётр'))
})

test('новый черновик без адресата: прежний текст красный', async () => {
  const text = READY + '<Маша> один' + CHECKED
  const s = session({ verdict: { kind: 'returned', note: 'факт', facts: [{ claim: 'а', to: ['Маша'] }] } })
  await s.step(text, { turnId: 't' })
  await s.draw('a', text)
  const reply = 'Неверно. ' + DRAFT + 'новый'
  await s.step(reply, { turnId: 't', during: () => s.verdict({ kind: 'passed' }) })
  assert.match(await s.draw('a', text), REPLACED)
  assert.match(await s.draw('b', reply), lineOf('ПРЕЖНИЙ ТЕКСТ НЕ ОТПРАВЛЯЙ', 'Маша'))
})

test('черновик сверен не до конца: «без правок» зелёным его не делает', async () => {
  for (const partial of [true, false]) {
    const s = session({ verdict: { kind: 'returned', note: 'факт', partial, facts: [{ claim: 'а', to: ['Маша'] }] } })
    const text = DRAFT + '<Маша> текст'
    await s.step(text, { turnId: 't' })
    await s.draw('a', text)
    await s.complete()
    await s.step(CLEAN + '<Маша>' + CHECKED, { turnId: 'u' })
    if (partial) assert.doesNotMatch(await s.draw('a', text), GREEN)
    else assert.match(await s.draw('a', text), GREEN)
  }
})

test('сверка оборвалась: без подтверждения красный только текст с сомнительным фактом', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт', partial: true, facts: [{ claim: 'а', to: ['Маша'] }] } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  await s.step('Проверить нечем.', { turnId: 't' })
  const shown = await s.draw('b', 'Проверить нечем.')
  assert.match(shown, lineOf('НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', 'Маша'))
  assert.match(shown, lineOf('ИТОГ СВЕРКИ ФАКТОВ НЕ ПОЛУЧЕН', 'Олег, Пётр'))
})

test('чей факт, не нашлось: без подтверждения красные все', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт', partial: true, facts: [{ claim: 'а' }] } })
  await s.step(THREE, { turnId: 't' })
  await s.draw('a', THREE)
  await s.step('Проверить нечем.', { turnId: 't' })
  assert.match(await s.draw('b', 'Проверить нечем.'), lineOf('НЕ ОТПРАВЛЯЙ: ФАКТ НЕ ПРОВЕРЕН', 'Маша, Олег, Пётр'))
})

// Тексты на экране: остаются те, что можно отправить или ждут проверки
const ID = '\nПроверил: a1234567'
const draftOf = (to, text) => 'ЧЕРНОВИК, НА ПРОВЕРКЕ: ' + to + '\n`' + text + '`'
const readyOf = (to, text) => 'ТЕКСТ ПРОВЕРЕН: ' + to + '\n`' + text + '`' + ID
const cleanOf = (to) => 'ПРОВЕРЕНО БЕЗ ПРАВОК: ' + to + ID
const REPORT = 'Привет. Отчёт за ноябрь готов, таблица во вложении, итоговая сумма внизу'
const REPORT2 = 'Привет. Отчёт за ноябрь готов, таблица во вложении, итоговая сумма наверху'
const KEYS = 'Ключи от склада лежат у охраны, пропуск закажу завтра утром'
const KEYS2 = 'Ключи от склада лежат у охраны, пропуск уже заказан, забирай завтра утром'

// Ход из одного ответа: шаг, отрисовка, конец
async function say(s, id, answer) {
  await s.step(answer)
  await s.draw(id, answer)
  await s.complete()
}

test('исправленный черновик: прежнего текста на экране нет, новый есть', async () => {
  for (const next of [readyOf('Маша', REPORT2), draftOf('Маша', REPORT2)]) {
    const s = session()
    await say(s, 'a', draftOf('Маша', REPORT))
    await say(s, 'b', next)
    assert.equal(await s.draw('a', draftOf('Маша', REPORT)), '')
    assert.match(await s.draw('b', next), /итоговая сумма наверху/)
  }
})

test('черновик, исправление, снова проверка, итог: остаётся один текст, зелёный', async () => {
  const s = session()
  const answers = [draftOf('Маша', REPORT), 'Поправил.\n\n' + draftOf('Маша', REPORT2), cleanOf('Маша')]
  for (const [i, a] of answers.entries()) await say(s, 'r' + i, a)
  assert.equal(await s.draw('r0', answers[0]), '')
  assert.match(await s.draw('r1', answers[1]), /^Поправил\.\n\nЧЕРНОВИК[^]*наверху`\n=== ПРОВЕРЕНО: Маша === [\d:]+ ===$/)
  assert.equal(s.color(), 'green')
  // Прошедший без правок второй раз не печатается
  assert.doesNotMatch(await s.draw('r2', answers[2]), /Отчёт/)
})

test('в ответе два текста, отменён один: второй и разбор на месте, рамка о втором', async () => {
  const both = 'Нашёл причину.\n\n' + draftOf('Маша', REPORT) + '\n\nЭто для Олега.\n\n' + draftOf('Олег', KEYS) + '\n\nТест зелёный.'
  const rest = 'Нашёл причину.\n\nЭто для Олега.\n\n' + draftOf('Олег', KEYS) + '\n\nТест зелёный.'
  for (const order of [['fix', 'clean'], ['clean', 'fix']]) {
    const s = session()
    await say(s, 'a', both)
    for (const what of order) {
      await say(s, what, what === 'fix' ? readyOf('Маша', REPORT2) : cleanOf('Олег'))
      if (what === 'fix' && order[0] === 'fix') {
        assert.match(await s.draw('a', both), /ЧЕРНОВИК === НА ПРОВЕРКЕ: Олег === [\d:]+ ===$/)
        assert.equal(s.color(), 'yellow')
      }
    }
    const shown = await s.draw('a', both)
    assert.ok(shown.startsWith(rest + '\n'), shown)
    assert.match(shown.slice(rest.length), /^\n=== ПРОВЕРЕНО: Олег === [\d:]+ ===$/)
    assert.equal(s.color(), 'green')
  }
})

test('второе сообщение тому же человеку прежнего не трогает', async () => {
  const s = session()
  const [first, second] = [draftOf('Маша', REPORT), draftOf('Маша, вторым сообщением', KEYS)]
  await say(s, 'a', first)
  await say(s, 'b', second)
  assert.match(await s.draw('a', first), /внизу`\n=== ЧЕРНОВИК === НА ПРОВЕРКЕ: Маша ===/)
  await say(s, 'c', cleanOf('Маша'))
  assert.match(await s.draw('a', first), GREEN)
  assert.match(await s.draw('b', second), /утром`\n=== ЧЕРНОВИК === НА ПРОВЕРКЕ: Маша, вторым сообщением ===/)
  // Повтор итога о первом второму не достаётся
  await say(s, 'd', 'Повторяю.\n' + cleanOf('Маша'))
  assert.match(await s.draw('b', second), /=== ЧЕРНОВИК === НА ПРОВЕРКЕ/)
})

test('второе сообщение исправлено под пометкой первого: первое остаётся зелёным', async () => {
  const s = session()
  const answers = [readyOf('Маша', REPORT), draftOf('Маша, вторым сообщением', KEYS), readyOf('Маша', KEYS2)]
  for (const [i, a] of answers.entries()) await say(s, 'r' + i, a)
  const first = await s.draw('r0', answers[0])
  assert.ok(first.startsWith(answers[0]), first)
  assert.match(first, GREEN)
  assert.equal(await s.draw('r1', answers[1]), '')
  assert.match(await s.draw('r2', answers[2]), GREEN)
})

test('оба сообщения ещё на проверке: исправленное закрывает то, на которое похоже', async () => {
  const s = session()
  const [first, second] = [draftOf('Маша', REPORT), draftOf('Маша, вторым сообщением', KEYS)]
  await say(s, 'a', first)
  await say(s, 'b', second)
  await say(s, 'c', readyOf('Маша', KEYS2))
  assert.match(await s.draw('a', first), /внизу`\n=== ЧЕРНОВИК === НА ПРОВЕРКЕ: Маша ===/)
  assert.equal(await s.draw('b', second), '')
})

test('снятый черновик исчезает; чей итог, не ясно — остаются оба', async () => {
  const dropped = 'ЧЕРНОВИК СНЯТ: Маша' + ID
  const s = session()
  await say(s, 'a', 'Разбор.\n\n' + draftOf('Маша', REPORT))
  await say(s, 'b', dropped)
  assert.equal(await s.draw('a', 'Разбор.\n\n' + draftOf('Маша', REPORT)), 'Разбор.')
  // Снят и уже проверенный текст
  const r = session()
  await say(r, 'a', readyOf('Маша', REPORT))
  await say(r, 'b', dropped)
  assert.equal(await r.draw('a', readyOf('Маша', REPORT)), '')
  const two = session()
  const texts = [draftOf('Маша, чат', REPORT), draftOf('Маша, почта', KEYS)]
  for (const [i, a] of texts.entries()) await say(two, 'r' + i, a)
  await say(two, 'c', dropped)
  for (const [i, a] of texts.entries()) assert.ok((await two.draw('r' + i, a)).startsWith(a))
})

test('снят новый черновик, а выше проверенный текст тому же адресату: исчезает черновик', async () => {
  const s = session()
  await say(s, 'a', readyOf('Маша', REPORT))
  await say(s, 'b', draftOf('Маша', KEYS))
  await say(s, 'c', 'ЧЕРНОВИК СНЯТ: Маша' + ID)
  assert.match(await s.draw('a', readyOf('Маша', REPORT)), GREEN)
  assert.equal(await s.draw('b', draftOf('Маша', KEYS)), '')
})

test('вернули из-за убранного текста: сосед сверен и зеленеет по своему итогу', async () => {
  const both = draftOf('Маша', REPORT) + '\n\n' + draftOf('Олег', KEYS)
  for (const [to, partial, frame] of [['Маша', false, GREEN], ['Олег', false, /ИТОГ СВЕРКИ/], ['Маша', true, /ИТОГ СВЕРКИ/]]) {
    const s = session({ verdict: { kind: 'returned', note: 'факт', facts: [{ to: [to] }], partial } })
    await s.step(both, { turnId: 't' })
    await s.draw('a', both)
    await s.step(draftOf('Маша', REPORT2), { turnId: 't' })
    s.verdict({ kind: 'passed' })
    await s.complete()
    assert.match(await s.draw('a', both), /\n=== ЧЕРНОВИК === НА ПРОВЕРКЕ: Олег ===/)
    await say(s, 'c', cleanOf('Олег'))
    assert.match(await s.draw('a', both), frame, to + partial)
    assert.doesNotMatch(await s.draw('a', both), /Отчёт/)
  }
})

test('снят один из двух ждущих под одной пометкой: чей итог, не ясно, остаются оба', async () => {
  const s = session()
  const both = draftOf('Маша', REPORT) + '\n\n' + draftOf('Маша', KEYS)
  await say(s, 'a', both)
  await say(s, 'b', 'ЧЕРНОВИК СНЯТ: Маша' + ID)
  assert.ok((await s.draw('a', both)).startsWith(both))
})

test('короткий черновик исправлен другими словами: остаётся с красной рамкой', async () => {
  const s = session()
  await say(s, 'a', draftOf('Маша', 'Да, завтра удобно'))
  await say(s, 'b', readyOf('Маша', 'Завтра выходной, пришли мне список гостей и адрес'))
  assert.match(await s.draw('a', draftOf('Маша', 'Да, завтра удобно')), /удобно`\n=== ВОЗВРАЩЁН, ИТОГ НИЖЕ/)
})

test('тот же текст показан ещё раз: прежняя копия исчезает', async () => {
  const s = session()
  await say(s, 'a', readyOf('Маша', KEYS))
  await say(s, 'b', 'Ещё не отправлено.\n' + readyOf('Маша', KEYS))
  assert.equal(await s.draw('a', readyOf('Маша', KEYS)), '')
  assert.match(await s.draw('b', 'Ещё не отправлено.\n' + readyOf('Маша', KEYS)), GREEN)
})

test('границы не ясны или строки в ответе не нашлись: текст на экране', async () => {
  const unclear = 'Тут неясно.\n' + draftOf('Маша', REPORT)
  const s = session()
  await say(s, 'a', unclear)
  await say(s, 'b', readyOf('Маша', REPORT2))
  assert.ok((await s.draw('a', unclear)).startsWith(unclear))
  assert.match(await s.draw('a', unclear), REPLACED)
  // Тот же текст, но с другими отступами: ключ прежний, а строк таких нет
  const r = session()
  const first = draftOf('Маша', REPORT)
  await say(r, 'a', first)
  await say(r, 'b', readyOf('Маша', REPORT2))
  const spaced = first.replace('\n', '\n\n')
  assert.match(await r.draw('a', spaced), /внизу`\n=== ЕСТЬ НОВАЯ ВЕРСИЯ, СМОТРИ НИЖЕ: /)
})

test('возврат сам текст не прячет, прячет новый', async () => {
  const s = session({ verdict: { kind: 'returned', note: 'факт', facts: [{ to: ['Маша'] }] } })
  const first = readyOf('Маша', REPORT)
  await s.step(first, { turnId: 't' })
  await s.draw('a', first)
  await s.step('Смотрю.', { turnId: 't', toolUses: [{}] })
  assert.match(await s.draw('a', first), /внизу`[^]*СВЕРЯЮ ФАКТ/)
  s.verdict({ kind: 'passed' })
  await s.step(draftOf('Маша', REPORT2), { turnId: 't' })
  assert.equal(await s.draw('a', first), '')
})

test('уточнение в пометке другое, слова во многом новые: черновик закрывает только его итог', async () => {
  const [old, fresh] = ['Ключи от склада лежат у охраны, пропуск закажу завтра утром', 'Ключи от склада забери сегодня, пропуск у охраны оформлен на твоё имя']
  for (const [kind, isGone] of [[readyOf, true], [draftOf, false]]) {
    const s = session()
    await say(s, 'a', draftOf('Маша, личный чат', old))
    await say(s, 'b', kind('Маша', fresh))
    assert.equal(await s.draw('a', draftOf('Маша, личный чат', old)) === '', isGone)
  }
})

test('проверенный текст рядом с черновиком убран: его строки под ответом нет', async () => {
  const s = session()
  const both = readyOf('Маша', REPORT) + '\n\n' + draftOf('Олег', KEYS)
  await say(s, 'a', both)
  assert.match(await s.draw('a', both), /\n=== ПРОВЕРЕНО: Маша ===/)
  await say(s, 'b', readyOf('Маша', REPORT2))
  assert.match(await s.draw('a', both), /^ЧЕРНОВИК, НА ПРОВЕРКЕ: Олег\n.*\n=== ЧЕРНОВИК === НА ПРОВЕРКЕ: Олег === [\d:]+ ===$/)
})

test('прошёл проверку, а сосед по ответу ещё ждёт: отдельное сообщение его не закрывает', async () => {
  const s = session()
  const both = draftOf('Маша', 'Ключи от склада лежат у охраны, пропуск закажу завтра утром') + '\n\n' + draftOf('Олег', REPORT)
  await say(s, 'a', both)
  await say(s, 'b', cleanOf('Маша'))
  await say(s, 'c', draftOf('Маша', 'Ключи от склада забери сегодня, пропуск у охраны оформлен на твоё имя'))
  assert.ok((await s.draw('a', both)).startsWith(both))
})

test('рамку не удалось записать: текст уберёт следующая версия', async () => {
  const s = session()
  const first = draftOf('Маша', REPORT)
  await say(s, 'a', first)
  // Две попытки сменить рамку и две — убрать текст
  s.failSet.left = 4
  await s.step(draftOf('Маша', REPORT2))
  assert.ok((await s.draw('a', first)).startsWith(first))
  await s.step(readyOf('Маша', REPORT2))
  assert.equal(await s.draw('a', first), '')
})

test('рамку убрать не удалось записать: текст остаётся и ответ не срывается', async () => {
  const s = session()
  await say(s, 'a', draftOf('Маша', REPORT))
  s.failSet.left = 99
  await s.step(readyOf('Маша', REPORT2))
  s.failSet.left = 0
  assert.ok((await s.draw('a', draftOf('Маша', REPORT))).startsWith(draftOf('Маша', REPORT)))
})

test('isVersion: одинаковая пометка ещё не новая версия', () => {
  const text = (to, words, isOpen) => ({ to, words: wordsOf(words), isOpen })
  const cases = [
    ['Маша', REPORT2, 'Маша', REPORT, false, true],
    ['Маша', KEYS, 'Маша', REPORT, true, false],
    ['Маша', KEYS, 'Маша', REPORT, false, false],
    ['Маша, чат', REPORT2, 'Маша', REPORT, true, true],
    ['Маша, чат', REPORT2, 'Маша, почта', REPORT, true, false],
    ['Олег', REPORT, 'Маша', REPORT, true, false],
    ['', REPORT, '', REPORT, true, false],
    // Короткое новое сообщение словами из длинного проверенного его не убирает
    ['Маша', 'Готово, заходи: пропуск на складе, ключи у охраны', 'Маша', 'Всё готово, чтобы забрать коробки. Заходи завтра утром: пропуск оформлен, лежит на складе у входа, ключи от второго этажа у охраны, спроси старшего смены и распишись в журнале за каждую коробку', false, false],
    // «Вторым сообщением» — отдельный текст при любых словах, обратное ещё не сказано
    ['Маша, вторым сообщением', REPORT2, 'Маша', REPORT, false, false],
    ['Маша, вторым сообщением', REPORT2, 'Маша', REPORT, true, false],
    ['Маша', REPORT2, 'Маша, вторым сообщением', REPORT, true, true],
    ['Маша', 'Завтра выходной, пришли мне список гостей и адрес', 'Маша', 'Да, завтра удобно', true, false],
    ['Маша', 'Встреча завтра в десять вечера', 'Маша', 'Встреча завтра в десять утра', false, true],
    ['Маша', 'Ок', 'Маша', 'Ок', true, true],
    ['Маша', 'Встреча завтра ровно в десять вечера', 'Маша', 'Встреча завтра ровно в десять', false, true],
    // Коротких слов мало: совпадение случайно, если это не тот же текст
    ['Маша', 'Готово, стенд обновил', 'Маша', 'Готово, стенд обновил вчера вечером', false, false],
    ['Маша', 'Готово, стенд обновил', 'Маша', 'Готово, стенд обновил', false, true],
  ]
  for (const [to, words, oldTo, old, isOpen, want] of cases) assert.equal(isVersion(text(to, words), text(oldTo, old, isOpen)), want, to + ' ' + words + ' | ' + oldTo + ' ' + old)
})

test('without: убирает строки, соседние абзацы целы', () => {
  assert.equal(without('А\n\nX\n\n  - Б', ['X']), 'А\n\n  - Б')
  assert.equal(without('X\nY', ['X', 'Y']), '')
  assert.equal(without('X X', ['X']), undefined)
  assert.equal(without('А', ['X']), undefined)
})
