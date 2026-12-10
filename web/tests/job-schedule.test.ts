import assert from 'node:assert/strict'
import test from 'node:test'
import { localInput, scheduledInstant } from '../src/job-schedule.ts'

test('local schedule preserves milliseconds and can be cleared', () => {
  const instant = new Date(2030, 0, 15, 10, 20, 30, 125).toISOString()
  assert.equal(localInput(instant), '2030-01-15T10:20:30.125')
  assert.equal(scheduledInstant('2030-01-15T10:20:30.125'), instant)
  assert.equal(scheduledInstant('', instant), null)
  assert.throws(() => scheduledInstant('2030-02-30T10:20'), RangeError)
})

test('changing only priority keeps the selected instant during a repeated local hour', () => {
  const previous = process.env.TZ
  try {
    process.env.TZ = 'America/New_York'
    const secondOccurrence = '2026-11-01T06:30:00Z'
    assert.equal(localInput(secondOccurrence), '2026-11-01T01:30')
    assert.equal(scheduledInstant('2026-11-01T01:30', secondOccurrence), secondOccurrence)
    assert.throws(() => scheduledInstant('2026-03-08T02:30'), RangeError)
  } finally {
    if (previous === undefined) delete process.env.TZ
    else process.env.TZ = previous
  }
})
