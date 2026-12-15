import assert from 'node:assert/strict'
import test from 'node:test'
import { ESLint } from 'eslint'

test('the portal linter enforces accessibility rules in TSX', async () => {
  const eslint = new ESLint()
  const options = { filePath: 'src/fixture.tsx' }
  const [invalid] = await eslint.lintText(
    'export const logo = <img src="/logo.svg" />',
    options,
  )
  assert.ok(
    invalid.messages.some(
      (message) =>
        message.ruleId === 'jsx-a11y/alt-text' && message.severity === 2,
    ),
  )

  const [valid] = await eslint.lintText(
    'export const logo = <img src="/logo.svg" alt="Router" />',
    options,
  )
  assert.deepEqual(valid.messages, [])
})
