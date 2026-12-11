// Run with `npm test` (Node's own test runner, no extra dependency).
import assert from 'node:assert/strict'
import test from 'node:test'
import { dispositionFilename } from './download.ts'

test('reads the quoted name the backend sends', () => {
  const id = '0190a8f0-7c1e-7d3a-9a55-3f1c2b4d5e6f'
  assert.equal(dispositionFilename(`attachment; filename="report-${id}.zip"`), `report-${id}.zip`)
})

test('reads an unquoted name', () => {
  assert.equal(dispositionFilename('attachment; filename=report.zip; size=12'), 'report.zip')
})

test('unescapes quotes inside a quoted name', () => {
  assert.equal(dispositionFilename('attachment; filename="my \\"big\\" report.zip"'), 'my "big" report.zip')
})

test('prefers the encoded name over the plain one', () => {
  const header = `attachment; filename="rapport.zip"; filename*=UTF-8''rapport%20%C3%A9t%C3%A9.zip`
  assert.equal(dispositionFilename(header), 'rapport été.zip')
})

test('falls back to the plain name when the encoded one is broken', () => {
  assert.equal(dispositionFilename(`attachment; filename*=UTF-8''%E0%A4%A; filename="ok.zip"`), 'ok.zip')
})

test('drops any folder part', () => {
  assert.equal(dispositionFilename('attachment; filename="../../etc/report.zip"'), 'report.zip')
  assert.equal(dispositionFilename('attachment; filename="C:\\\\tmp\\\\report.zip"'), 'report.zip')
})

test('gives null when there is no usable name', () => {
  assert.equal(dispositionFilename(null), null)
  assert.equal(dispositionFilename(''), null)
  assert.equal(dispositionFilename('attachment'), null)
  assert.equal(dispositionFilename('attachment; filename=""'), null)
})
